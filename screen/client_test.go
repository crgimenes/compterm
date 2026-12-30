package screen

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/crgimenes/compterm/protocol"
	"github.com/crgimenes/compterm/stream"
)

// dialClient returns both ends of a real websocket: the server-side Client,
// without background goroutines, and the viewer's connection.
func dialClient(t *testing.T) (*Client, *websocket.Conn) {
	t.Helper()

	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		conns <- conn
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	viewer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = viewer.CloseNow() })

	c := &Client{
		bs:      stream.New(),
		conn:    <-conns,
		outbuff: make([]byte, protocol.BufferSize),
		done:    make(chan struct{}),
	}
	t.Cleanup(c.Close)
	return c, viewer
}

func TestCloseIsSafeConcurrently(t *testing.T) {
	for range 50 {
		c, _ := dialClient(t)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				c.Close()
			})
		}
		close(start)
		wg.Wait()

		if !c.IsClosed() {
			t.Fatal("client is still open after Close")
		}
	}
}

func TestCloseStopsIdleWriteLoop(t *testing.T) {
	c, _ := dialClient(t)

	stopped := make(chan struct{})
	go func() {
		c.writeLoop()
		close(stopped)
	}()

	c.Close()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("writeLoop is still blocked after Close")
	}
}

func TestBroadcastDropsClientWithFullQueue(t *testing.T) {
	c, _ := dialClient(t)
	s := &Screen{Clients: []*Client{c}}
	chunk := make([]byte, protocol.BufferSize-protocol.Overhead)

	// Nothing drains the queue: writeLoop is not running.
	for range maxQueued/len(chunk) + 2 {
		s.broadcast(protocol.MSG, chunk)
	}

	if !c.IsClosed() || len(s.Clients) != 0 {
		t.Fatalf("closed=%v attached=%d, want the client dropped", c.IsClosed(), len(s.Clients))
	}
	if c.bs.Len() > maxQueued+protocol.BufferSize {
		t.Fatalf("queue grew to %d bytes", c.bs.Len())
	}
}

func TestSendReportsFullQueue(t *testing.T) {
	c := bareClient()
	_, err := c.bs.Write(make([]byte, maxQueued+1))
	if err != nil {
		t.Fatal(err)
	}

	err = c.Send(protocol.MSG, []byte("x"))
	if !errors.Is(err, errSlowClient) {
		t.Fatalf("Send = %v, want %v", err, errSlowClient)
	}
}
