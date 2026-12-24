package quic

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"github.com/sagernet/quic-go/internal/utils"
	"github.com/sagernet/quic-go/internal/wire"
)

type onDoneContext struct {
	context.Context
	onDone func()
}

func (c *onDoneContext) Done() <-chan struct{} {
	if c.onDone != nil {
		c.onDone()
	}
	return c.Context.Done()
}

func TestDatagramReceiveQueueFIFO(t *testing.T) {
	q := newDatagramQueue(func() {}, utils.DefaultLogger)
	inputs := [][]byte{
		[]byte("first"),
		{}, // zero-length datagram must be preserved
		[]byte("third"),
	}
	for _, in := range inputs {
		q.HandleDatagramFrame(&wire.DatagramFrame{Data: in})
	}
	for i, want := range inputs {
		got, err := q.Receive(t.Context())
		if err != nil {
			t.Fatalf("Receive[%d] error: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Receive[%d] = %q, want %q", i, got, want)
		}
	}
}

func TestDatagramReceiveQueueDrainAfterClose(t *testing.T) {
	q := newDatagramQueue(func() {}, utils.DefaultLogger)
	q.HandleDatagramFrame(&wire.DatagramFrame{Data: []byte("one")})
	q.HandleDatagramFrame(&wire.DatagramFrame{Data: []byte("two")})

	closeErr := errors.New("connection closed")
	q.CloseWithError(closeErr)

	for _, want := range []string{"one", "two"} {
		got, err := q.Receive(t.Context())
		if err != nil {
			t.Fatalf("Receive(%q) error: %v", want, err)
		}
		if string(got) != want {
			t.Fatalf("Receive = %q, want %q", got, want)
		}
	}
	for range 2 {
		got, err := q.Receive(t.Context())
		if !errors.Is(err, closeErr) || got != nil {
			t.Fatalf("after drain Receive = (%q, %v), want (nil, %v)", got, err, closeErr)
		}
	}
}

func TestDatagramReceiveQueueCloseRace(t *testing.T) {
	q := newDatagramQueue(func() {}, utils.DefaultLogger)
	closeErr := errors.New("closed right after final enqueue")

	var hooked bool
	ctx := &onDoneContext{
		Context: t.Context(),
		onDone: func() {
			if hooked {
				return
			}
			hooked = true
			// Runs right as Receive enters its blocking select after observing an empty queue.
			q.HandleDatagramFrame(&wire.DatagramFrame{Data: []byte("final-packet")})
			// Drain h.rcvd so ONLY h.closed is selectable, deterministically exercising the race.
			select {
			case <-q.rcvd:
			default:
			}
			q.CloseWithError(closeErr)
		},
	}

	got, err := q.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive dropped final packet on close race: err=%v", err)
	}
	if string(got) != "final-packet" {
		t.Fatalf("Receive = %q, want %q", got, "final-packet")
	}

	got, err = q.Receive(t.Context())
	if !errors.Is(err, closeErr) || got != nil {
		t.Fatalf("subsequent Receive = (%q, %v), want (nil, %v)", got, err, closeErr)
	}
}

func TestDatagramReceiveQueueConcurrent(t *testing.T) {
	q := newDatagramQueue(func() {}, utils.DefaultLogger)
	closeErr := errors.New("done")
	const total = maxDatagramRcvQueueLen * 4

	var wg sync.WaitGroup
	wg.Go(func() {
		var buf [4]byte
		for i := range total {
			binary.BigEndian.PutUint32(buf[:], uint32(i))
			q.HandleDatagramFrame(&wire.DatagramFrame{Data: buf[:]})
		}
		q.CloseWithError(closeErr)
	})

	var received int
	var last int64 = -1
	for {
		data, err := q.Receive(t.Context())
		if err != nil {
			if !errors.Is(err, closeErr) {
				t.Fatalf("unexpected Receive error: %v", err)
			}
			break
		}
		if len(data) != 4 {
			t.Fatalf("unexpected payload len %d", len(data))
		}
		seq := int64(binary.BigEndian.Uint32(data))
		if seq <= last {
			t.Fatalf("out-of-order or duplicate sequence: %d after %d", seq, last)
		}
		last = seq
		received++
	}
	wg.Wait()
	if received == 0 {
		t.Fatal("received zero datagrams")
	}
	if len(q.rcvQueue) != 0 {
		t.Fatalf("rcvQueue not empty after close error: len=%d", len(q.rcvQueue))
	}
}
