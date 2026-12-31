package server

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/murongg/SubLane/internal/gateway"
	"github.com/murongg/SubLane/internal/upstream"
)

var (
	errRequestBodyTimeout = errors.New("request_body_timeout")
	errRequestBodyRead    = errors.New("request_body_read_failed")
)

// BodyBudget is shared by all workspace handlers, including newly loaded ones.
// Count input bytes, not heap bytes. One maximum-sized request can occupy the
// entire budget because SDK translation uses several copies of its input.
type BodyBudget struct {
	mu   sync.Mutex
	used int64
}

type budgetReader struct {
	io.Reader
	budget                    *BodyBudget
	limit, reserved, received int64
}

func (h *keyHTTP) budgetReader(body io.Reader) *budgetReader {
	return &budgetReader{Reader: body, budget: h.budget, limit: max(upstream.DefaultMaxRequestBody, h.gateway.MaxRequestBody())}
}

func (r *budgetReader) reserve(size int64) error {
	// Small requests are already bounded by the existing request slots.
	// A single large upload must not crowd them out across workspaces.
	if size <= 64<<10 || size <= r.reserved {
		return nil
	}
	extra := size - r.reserved
	r.budget.mu.Lock()
	defer r.budget.mu.Unlock()
	if extra > r.limit-r.budget.used {
		return gateway.ErrBusy
	}
	r.budget.used += extra
	r.reserved = size
	return nil
}

func (r *budgetReader) release() {
	r.budget.mu.Lock()
	r.budget.used -= r.reserved
	r.reserved = 0
	r.budget.mu.Unlock()
}

func (r *budgetReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.received += int64(n)
	// Charge unknown-length uploads as they arrive, before buffering the next chunk.
	if e := r.reserve(r.received); e != nil {
		return 0, e
	}
	return n, err
}

type uploadReader struct {
	reader     io.Reader
	controller *http.ResponseController
	idle       time.Duration
	deadline   time.Time
}

func (r *uploadReader) renewDeadline() {
	deadline := time.Now().Add(r.idle)
	if r.deadline.Before(deadline) {
		deadline = r.deadline
	}
	_ = r.controller.SetReadDeadline(deadline)
}

func (r *uploadReader) Read(p []byte) (int, error) {
	// A trickle of bytes must not retain a gateway slot indefinitely.
	if !time.Now().Before(r.deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := r.reader.Read(p)
	// Zero-byte reads do not prove upload progress.
	if n > 0 && err == nil {
		r.renewDeadline()
	}
	return n, err
}

func readRequestBody(controller *http.ResponseController, body io.Reader) ([]byte, error) {
	return readRequestBodySized(controller, body, -1, 0)
}

func readRequestBodySized(controller *http.ResponseController, body io.Reader, contentLength, limit int64) ([]byte, error) {
	r := &uploadReader{reader: body, controller: controller, idle: 30 * time.Second, deadline: time.Now().Add(5 * time.Minute)}
	r.renewDeadline()
	// An upload deadline must never become a deadline on generation or the next keep-alive request.
	defer controller.SetReadDeadline(time.Time{})
	if contentLength <= 0 {
		return io.ReadAll(r)
	}
	// Pre-size once to avoid io.ReadAll doubling growth on multi-megabyte payloads.
	initial := contentLength
	if limit > 0 && initial > limit {
		initial = limit
	}
	// Cap initial preallocation for untrusted large Content-Length headers to prevent instant OOM
	// before bytes actually arrive, while still covering typical multi-MB payloads in one allocation.
	const maxPrealloc = 16 << 20
	if initial > maxPrealloc {
		initial = maxPrealloc
	}
	buf := make([]byte, 0, initial+1)
	for {
		if len(buf) == cap(buf) {
			// Grow cleanly once the initial capacity is filled.
			next := cap(buf) * 2
			if limit > 0 && int64(next) > limit+1 {
				next = int(limit + 1)
			}
			if next <= cap(buf) {
				next = cap(buf) + 512
			}
			grown := make([]byte, len(buf), next)
			copy(grown, buf)
			buf = grown
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return buf, err
		}
	}
}
