package push

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A firewall that forgets a connection drops what is sent into it and says
// nothing. The next batch may be lost, but not the minutes until TCP gives
// up: the ping closes the connection and the one after goes out on a new one.
func TestSilentConnectionIsReplaced(t *testing.T) {
	oldAfter, oldTimeout := pingAfter, pingTimeout
	pingAfter, pingTimeout = 100*time.Millisecond, 100*time.Millisecond
	defer func() { pingAfter, pingTimeout = oldAfter, oldTimeout }()

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("HTTP/%d, the ping needs HTTP/2", r.ProtoMajor)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var dials atomic.Int32
	var forgotten atomic.Int32 // connections up to this number are dead
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			n := dials.Add(1)
			out, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				in.Close()
				return
			}
			pipe := func(dst, src net.Conn) {
				defer dst.Close()
				buf := make([]byte, 32<<10)
				for {
					k, err := src.Read(buf)
					if err != nil {
						return
					}
					if n <= forgotten.Load() {
						continue
					}
					if _, err := dst.Write(buf[:k]); err != nil {
						return
					}
				}
			}
			go pipe(out, in)
			go pipe(in, out)
		}
	}()

	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New("https://"+ln.Addr().String(), "tok", ca, 30*time.Second, "test")
	if err != nil {
		t.Fatal(err)
	}
	body, err := Encode(payload())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(context.Background(), body); err != nil {
		t.Fatal(err)
	}

	forgotten.Store(1)
	start := time.Now()
	if _, err := c.Send(context.Background(), body); err != nil && !Retryable(err) {
		t.Errorf("a lost connection must keep the batch: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("found the dead connection after %v", took)
	}
	if _, err := c.Send(context.Background(), body); err != nil {
		t.Errorf("the batch after it: %v", err)
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("%d connections, want 2", n)
	}
}
