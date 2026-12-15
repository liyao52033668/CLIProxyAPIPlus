package proto

import (
	"bytes"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func newTestH2StreamPair(t *testing.T, sendWindow, connWindow int32) (*H2Stream, *http2.Framer, net.Conn) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	clientFramer := http2.NewFramer(clientConn, clientConn)
	serverFramer := http2.NewFramer(serverConn, serverConn)

	s := &H2Stream{
		framer:     clientFramer,
		conn:       clientConn,
		streamID:   1,
		dataCh:     make(chan []byte, 16),
		doneCh:     make(chan struct{}),
		id:         "test-stream",
		sendWindow: sendWindow,
		connWindow: connWindow,
	}
	s.windowCond = sync.NewCond(&s.windowMu)
	go s.readLoop()
	return s, serverFramer, serverConn
}

func TestH2StreamWriteUnblocksImmediatelyOnClose(t *testing.T) {
	stream, _, _ := newTestH2StreamPair(t, 0, 0)

	errCh := make(chan error, 1)
	go func() {
		errCh <- stream.Write([]byte("blocked-payload"))
	}()

	// Give Write a moment to park on the zero send window.
	time.Sleep(20 * time.Millisecond)
	stream.Close()

	select {
	case err := <-errCh:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Write() error = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write() did not unblock after Close()")
	}

	// Subsequent Write on already-closed stream must fail immediately.
	if err := stream.Write([]byte("after-close")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write() after Close() error = %v, want io.ErrClosedPipe", err)
	}
}

func TestH2StreamWriteUnblocksImmediatelyOnReadLoopExit(t *testing.T) {
	stream, serverFramer, serverConn := newTestH2StreamPair(t, 0, 1024)

	errCh := make(chan error, 1)
	go func() {
		errCh <- stream.Write([]byte("blocked-until-rst"))
	}()

	time.Sleep(20 * time.Millisecond)
	if err := serverFramer.WriteRSTStream(1, http2.ErrCodeCancel); err != nil {
		t.Fatalf("WriteRSTStream() error = %v", err)
	}
	_ = serverConn.Close()

	select {
	case err := <-errCh:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Write() error = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write() did not unblock after readLoop exit on RST_STREAM")
	}

	select {
	case <-stream.Done():
	case <-time.After(time.Second):
		t.Fatal("stream.Done() was not closed after RST_STREAM")
	}
}

func TestH2StreamWriteResumesOnWindowUpdateWithoutGoroutineLeak(t *testing.T) {
	stream, serverFramer, _ := newTestH2StreamPair(t, 0, 0)
	defer stream.Close()

	const rounds = 20
	payload := bytes.Repeat([]byte("a"), 16)
	expected := bytes.Repeat(payload, rounds)

	// Drain DATA frames sent by the client.
	var received bytes.Buffer
	readDone := make(chan error, 1)
	go func() {
		for received.Len() < len(expected) {
			f, err := serverFramer.ReadFrame()
			if err != nil {
				readDone <- err
				return
			}
			if df, ok := f.(*http2.DataFrame); ok {
				received.Write(df.Data())
			}
		}
		readDone <- nil
	}()

	beforeGoroutines := runtime.NumGoroutine()

	writeDone := make(chan error, 1)
	go func() {
		for range rounds {
			if err := stream.Write(payload); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	// Reopen window incrementally to force multiple flow-control waits.
	for range rounds {
		if err := serverFramer.WriteWindowUpdate(0, uint32(len(payload))); err != nil {
			t.Fatalf("WriteWindowUpdate(conn) error = %v", err)
		}
		if err := serverFramer.WriteWindowUpdate(1, uint32(len(payload))); err != nil {
			t.Fatalf("WriteWindowUpdate(stream) error = %v", err)
		}
	}

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("Write() loop error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write() loop timed out waiting for WINDOW_UPDATE")
	}

	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("server ReadFrame error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server ReadFrame timed out")
	}

	if !bytes.Equal(received.Bytes(), expected) {
		t.Fatalf("received %d bytes, want %d bytes", received.Len(), len(expected))
	}

	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > beforeGoroutines+4 {
		t.Fatalf("goroutine count grew from %d to %d across %d window waits", beforeGoroutines, afterGoroutines, rounds)
	}
}
