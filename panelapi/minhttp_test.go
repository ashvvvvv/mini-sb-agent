package panelapi

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

type captured struct {
	line    string
	headers map[string]string
	body    []byte
}

func serveOnce(t *testing.T, reply string) (string, <-chan captured) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan captured, 1)
	done := make(chan struct{})
	t.Cleanup(func() { ln.Close(); <-done })
	go func() {
		defer close(done)
		defer close(ch)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		rd := bufio.NewReader(c)
		line, _ := rd.ReadString('\n')
		q := captured{line: strings.TrimSpace(line), headers: map[string]string{}}
		for {
			s, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			if s == "\r\n" {
				break
			}
			k, v, _ := strings.Cut(s, ":")
			q.headers[strings.ToLower(k)] = strings.TrimSpace(v)
		}
		n, _ := strconv.Atoi(q.headers["content-length"])
		q.body = make([]byte, n)
		if _, err = io.ReadFull(rd, q.body); err != nil {
			return
		}
		ch <- q
		io.WriteString(c, reply)
		io.Copy(io.Discard, c)
	}()
	return "http://" + ln.Addr().String(), ch
}
func response(code int, headers, body string) string {
	return fmt.Sprintf("HTTP/1.1 %d Test\r\n%sContent-Length: %d\r\n\r\n%s", code, headers, len(body), body)
}

const ledgerHeaders = "ETag: \"sha256-test\"\r\nX-Panel-Generation: pg_test\r\nX-Ledger-Committed-Seq: 3\r\nX-Ledger-Committed-Hash: digest\r\nX-Ledger-Recovery-Status: sealed_mismatch\r\nX-Ledger-Missing-Epochs: prev:3..4\r\nRetry-After: 6\r\nX-Server-Time: 123\r\n"

func TestMinHTTPMetadataOnly(t *testing.T) {
	for _, code := range []int{101, 204, 304, 200} {
		method := "GET"
		if code == 200 {
			method = "HEAD"
		}
		url, ch := serveOnce(t, fmt.Sprintf("HTTP/1.1 %d Test\r\n%sContent-Length: 888\r\n\r\n", code, ledgerHeaders))
		m := minHTTPClient{Timeout: time.Second}
		r, err := m.do(t.Context(), method, url, nil, nil)
		if err != nil || len(r.Body) != 0 || r.Headers["etag"] != "\"sha256-test\"" || r.Headers["x-panel-generation"] != "pg_test" || r.Headers["x-ledger-committed-seq"] != "3" {
			t.Fatalf("%d: %+v %v", code, r, err)
		}
		h := (<-ch).headers
		if h["accept-encoding"] != "identity" || h["connection"] != "close" || h["user-agent"] != "mini-agent/2" || h["accept"] != "application/json" {
			t.Fatal(h)
		}
	}
}
func TestMinHTTPChunksAndLimits(t *testing.T) {
	url, ch := serveOnce(t, "HTTP/1.1 200 OK\r\nTransfer-Encoding: ChUnKeD\r\n\r\n2;opt=x\r\nok\r\n0\r\n\r\n")
	m := minHTTPClient{Timeout: time.Second, UserAgent: "agent-test"}
	r, err := m.do(t.Context(), "POST", url, map[string]string{"accept": "text/plain"}, []byte("test"))
	if err != nil || string(r.Body) != "ok" {
		t.Fatal(r, err)
	}
	q := <-ch
	if string(q.body) != "test" || q.headers["user-agent"] != "agent-test" || q.headers["accept"] != "text/plain" {
		t.Fatal(q)
	}
	for _, bad := range []string{"X: " + strings.Repeat("x", 5000), strings.Repeat("X: 0123456789\r\n", 3000)} {
		url, _ := serveOnce(t, response(200, bad+"\r\n", ""))
		if _, err = m.do(t.Context(), "GET", url, nil, nil); err == nil {
			t.Fatal("accepted oversized headers")
		}
	}
}
func TestMinHTTPDialTimeout(t *testing.T) {
	url, _ := serveOnce(t, "")
	m := minHTTPClient{Timeout: 90 * time.Millisecond}
	start := time.Now()
	if _, err := m.do(t.Context(), "GET", url, nil, nil); err == nil || time.Since(start) > time.Second {
		t.Fatalf("request timeout: %v", err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := m.do(ctx, "GET", url, nil, nil); err == nil {
		t.Fatal("dial ignored expired context")
	}
}
