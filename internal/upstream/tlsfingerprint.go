package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/proxy"
)

// Claude accounts may opt in to presenting Claude Code's TLS handshake instead of Go's, as sub2api
// does. The ClientHello below reproduces Node.js 24.x, the runtime Claude Code ships on; its
// parameters come from sub2api's published capture (JA3 44f88fca027f27bab4bb08d4af15f23e, JA4
// t13d1714h1_5b57614c22b0_7baf387fc6ff). Node offers only http/1.1 over ALPN, so these connections
// use HTTP/1.1 like the real client.
func claudeCodeHello() *utls.ClientHelloSpec {
	curves := []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}
	signatures := []utls.SignatureScheme{0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0201}
	return &utls.ClientHelloSpec{
		CipherSuites: []uint16{
			0x1301, 0x1302, 0x1303, // TLS 1.3 AES-GCM and ChaCha20
			0xc02b, 0xc02f, 0xc02c, 0xc030, // ECDHE AES-GCM
			0xcca9, 0xcca8, // ECDHE ChaCha20-Poly1305
			0xc009, 0xc013, 0xc00a, 0xc014, // ECDHE AES-CBC
			0x009c, 0x009d, 0x002f, 0x0035, // RSA AES-GCM and AES-CBC
		},
		CompressionMethods: []uint8{0},
		TLSVersMin:         utls.VersionTLS10,
		TLSVersMax:         utls.VersionTLS13,
		// Node's extension order matters for the fingerprint.
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.GREASEEncryptedClientHelloExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{},
			&utls.SupportedCurvesExtension{Curves: curves},
			&utls.SupportedPointsExtension{SupportedPoints: []uint8{0}},
			&utls.SessionTicketExtension{},
			&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: signatures},
			&utls.SCTExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519}}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
			&utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}},
			// RFC 8446 requires pre_shared_key to be the final extension; OmitEmptyPsk omits it
			// on cold handshakes so the initial Node 24 JA3 stays identical while enabling TLS 1.3 resumption.
			&utls.UtlsPreSharedKeyExtension{},
		},
	}
}

var (
	fingerprintDialer  = &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	claudeSessionCache = utls.NewLRUClientSessionCache(64)
)

const connectTunnelTimeout = 15 * time.Second

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// dialFingerprinted opens addr directly or through the account's proxy, then performs the TLS
// handshake itself. http.Transport cannot apply a custom handshake inside its own proxy tunnel, so
// the tunnel (HTTP CONNECT or SOCKS5) is established here too.
func dialFingerprinted(ctx context.Context, exit *url.URL, addr string) (net.Conn, error) {
	return dialFingerprintedWith(ctx, exit, addr, claudeSessionCache, nil)
}

func dialFingerprintedWith(ctx context.Context, exit *url.URL, addr string, cache utls.ClientSessionCache, roots *x509.CertPool) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	conn, err := tunnel(ctx, exit, addr)
	if err != nil {
		return nil, err
	}
	client := utls.UClient(conn, &utls.Config{
		ServerName:                         host,
		NextProtos:                         []string{"http/1.1"},
		ClientSessionCache:                 cache,
		OmitEmptyPsk:                       true,
		PreferSkipResumptionOnNilExtension: true,
		RootCAs:                            roots,
	}, utls.HelloCustom)
	if err := client.ApplyPreset(claudeCodeHello()); err != nil {
		conn.Close()
		return nil, err
	}
	if err := client.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return newOrderedRequestConn(client, claudeCodeHeaderOrder), nil
}

func tunnel(ctx context.Context, exit *url.URL, addr string) (net.Conn, error) {
	if exit == nil {
		return fingerprintDialer.DialContext(ctx, "tcp", addr)
	}
	switch exit.Scheme {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if exit.User != nil {
			password, _ := exit.User.Password()
			auth = &proxy.Auth{User: exit.User.Username(), Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", exit.Host, auth, fingerprintDialer)
		if err != nil {
			return nil, err
		}
		contextual, ok := socks.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("socks5 dialer lacks context support")
		}
		return contextual.DialContext(ctx, "tcp", addr)
	case "http", "https":
		conn, err := fingerprintDialer.DialContext(ctx, "tcp", exit.Host)
		if err != nil {
			return nil, err
		}
		if exit.Scheme == "https" {
			secured := tls.Client(conn, &tls.Config{ServerName: exit.Hostname()})
			if err := secured.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			conn = secured
		}
		deadline := time.Now().Add(connectTunnelTimeout)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		_ = conn.SetDeadline(deadline)
		stopWatch := context.AfterFunc(ctx, func() {
			_ = conn.SetDeadline(time.Now())
		})
		request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: make(http.Header)}
		if exit.User != nil {
			password, _ := exit.User.Password()
			request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(exit.User.Username()+":"+password)))
		}
		if err := request.Write(conn); err != nil {
			stopWatch()
			conn.Close()
			return nil, err
		}
		br := bufio.NewReader(conn)
		response, err := http.ReadResponse(br, request)
		stopWatch()
		if err != nil {
			conn.Close()
			return nil, err
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			conn.Close()
			return nil, fmt.Errorf("proxy CONNECT: %s", response.Status)
		}
		if ctx.Err() != nil {
			conn.Close()
			return nil, ctx.Err()
		}
		_ = conn.SetDeadline(time.Time{})
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil
	}
	return nil, ErrUpstream
}

// fingerprintTransport clones base so each fingerprinted route keeps its own HTTP/1.1 pool and
// TLS session cache (preventing session ticket correlation across distinct proxy exits).
func fingerprintTransport(base *http.Transport, exit *url.URL) *http.Transport {
	transport := base.Clone()
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	cache := utls.NewLRUClientSessionCache(64)
	transport.DialTLSContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialFingerprintedWith(ctx, exit, addr, cache, nil)
	}
	return transport
}
