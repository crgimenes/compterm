package stream

import (
	"io"
	"testing"
	"testing/synctest"
)

func TestCloseDrainsBufferedData(t *testing.T) {
	s := New()
	if n, err := s.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Write([]byte("lost")); n != 0 || err != io.EOF {
		t.Fatalf("Write after close = %d, %v", n, err)
	}

	buf := make([]byte, 2)
	for _, want := range []string{"ab", "c"} {
		n, err := s.Read(buf)
		if err != nil || string(buf[:n]) != want {
			t.Fatalf("Read = %q, %v; want %q", buf[:n], err, want)
		}
	}
	if n, err := s.Read(buf); n != 0 || err != io.EOF {
		t.Fatalf("Read after draining = %d, %v", n, err)
	}
}

func TestWriteAndCloseWakeReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		type result struct {
			data string
			err  error
		}
		results := make(chan result, 3)
		for range 3 {
			go func() {
				var buf [1]byte
				n, err := s.Read(buf[:])
				results <- result{string(buf[:n]), err}
			}()
		}
		synctest.Wait()
		if len(results) != 0 {
			t.Fatal("Read returned on an empty open stream")
		}
		if _, err := s.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(results) != 1 || <-results != (result{data: "x"}) {
			t.Fatal("expected exactly one reader to consume the byte")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(results) != 2 {
			t.Fatal("Close did not wake both remaining readers")
		}
		for range 2 {
			if got := <-results; got != (result{err: io.EOF}) {
				t.Fatalf("blocked Read after close = %+v", got)
			}
		}
	})
}
