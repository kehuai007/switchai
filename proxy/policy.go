package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"switchai/config"
)

// The default pool retains the original 30-minute ResponseHeaderTimeout.
// Custom deadlines use one shared pool, never a transport per mapping.
var timedClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 0
	return &http.Client{Transport: tr}
}()

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

func requestPolicy(a *proxyAttempt) config.RoutingPolicy {
	if a != nil && a.run != nil {
		return a.run.policy
	}
	return config.RoutingPolicy{}
}

// Each send has its own cancellation scope. Stopping the header timer must
// leave a successful stream readable until EOF, cancellation, or Close.
func sendUpstream(req *http.Request, a *proxyAttempt) (*http.Response, error) {
	p := requestPolicy(a)
	client := upstreamClient
	ctx, cancel := context.WithCancelCause(req.Context())
	var header, whole *time.Timer
	expire := func() { cancel(context.DeadlineExceeded) }
	if p.HeaderSeconds > 0 {
		client = timedClient
		header = time.AfterFunc(seconds(p.HeaderSeconds), expire)
	}
	if p.NonStreamSeconds > 0 && a != nil && !a.stream {
		whole = time.AfterFunc(seconds(p.NonStreamSeconds), expire)
	}
	release := func() {
		if whole != nil {
			whole.Stop()
		}
		cancel(context.Canceled)
	}
	// Provider-specific headers such as X-Goog-Api-Key must not be
	// forwarded to a redirect destination. Keep the shared transport.
	if a != nil && a.provider != nil && a.provider.UpstreamProtocol != "" {
		client = &http.Client{Transport: client.Transport, Timeout: client.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req.WithContext(ctx))
	if header != nil {
		header.Stop()
	}
	if err != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		release()
		return nil, err
	}
	idle := seconds(p.IdleSeconds)
	if idle == 0 {
		idle = 3 * time.Minute
	}
	first := idle
	if a != nil && a.stream && p.FirstByteSeconds > 0 {
		first = seconds(p.FirstByteSeconds)
	}
	resp.Body = &idleReader{ReadCloser: resp.Body, ctx: ctx, expire: expire, release: release, idle: idle, next: first}
	return resp, nil
}

type idleReader struct {
	io.ReadCloser
	ctx             context.Context
	expire, release func()
	idle, next      time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(r.next, r.expire)
	n, err := r.ReadCloser.Read(p)
	timer.Stop()
	if n > 0 {
		r.next = r.idle
	}
	if errors.Is(context.Cause(r.ctx), context.DeadlineExceeded) {
		return n, context.DeadlineExceeded
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.release()
	return r.ReadCloser.Close()
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}
