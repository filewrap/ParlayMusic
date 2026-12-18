package livevoice

import (
	"bytes"
	"testing"
)

func frameOf(b byte, n int) Pcm48kFrame {
	return Pcm48kFrame{PCM: bytes.Repeat([]byte{b}, n)}
}

func TestCaptureQueueDropOldest(t *testing.T) {
	q := NewCaptureQueue(30) // 3 frames
	for i := byte(1); i <= 5; i++ {
		q.Push(frameOf(i, CallFrameBytes))
	}
	if q.Dropped() != 2 {
		t.Fatalf("dropped = %d, want 2", q.Dropped())
	}
	if q.Len() != 3 {
		t.Fatalf("len = %d, want 3", q.Len())
	}
	first, ok := q.Pop()
	if !ok || first.PCM[0] != 3 {
		t.Fatalf("first pop = %v ok=%v, want frame 3", first.PCM[:1], ok)
	}
	q.Clear()
	if q.Len() != 0 {
		t.Fatalf("len after clear = %d", q.Len())
	}
	if _, ok := q.Pop(); ok {
		t.Fatal("pop on empty queue returned ok")
	}
}

func TestPlaybackBufferPlain(t *testing.T) {
	b := NewPlaybackBuffer(6000, OverflowDropOldest, 0)
	b.Enqueue(frameOf(7, 100))
	out := b.Take(1920)
	if len(out) != 1920 || out[0] != 7 || out[99] != 7 || out[100] != 0 {
		t.Fatalf("plain take wrong: len=%d head=%v", len(out), out[:4])
	}
	if b.Len() != 0 {
		t.Fatalf("len = %d, want 0", b.Len())
	}
}

func TestPlaybackBufferJitterPrimingAndUnderrun(t *testing.T) {
	// 200 ms cushion at 192 bytes/ms = 38400 bytes.
	b := NewPlaybackBuffer(6000, OverflowDropOldest, 200)
	b.Enqueue(frameOf(1, 19200)) // 100 ms: below cushion
	out := b.Take(CallFrameBytes)
	if !bytes.Equal(out, make([]byte, CallFrameBytes)) {
		t.Fatal("priming take must be silence")
	}
	b.Enqueue(frameOf(2, 19200)) // now at cushion
	out = b.Take(CallFrameBytes)
	if out[0] != 1 {
		t.Fatalf("armed take head = %d, want 1", out[0])
	}
	// Drain to a tail smaller than one frame: underrun re-arms
	// and keeps the tail.
	for b.Len() >= CallFrameBytes {
		b.Take(CallFrameBytes)
	}
	tail := b.Len()
	out = b.Take(CallFrameBytes)
	if !bytes.Equal(out, make([]byte, CallFrameBytes)) {
		t.Fatal("underrun take must be silence")
	}
	if b.Len() != tail {
		t.Fatalf("underrun dropped tail: %d -> %d", tail, b.Len())
	}
	// MarkReady releases the short tail.
	b.MarkReady()
	out = b.Take(CallFrameBytes)
	if len(out) != CallFrameBytes {
		t.Fatalf("mark-ready take len = %d", len(out))
	}
}

func TestPlaybackBufferFlushReprimes(t *testing.T) {
	b := NewPlaybackBuffer(6000, OverflowDropOldest, 200)
	b.Enqueue(frameOf(3, 38400))
	b.Take(CallFrameBytes)
	b.Flush()
	if b.Len() != 0 {
		t.Fatalf("len after flush = %d", b.Len())
	}
	b.Enqueue(frameOf(4, 19200)) // below cushion again
	out := b.Take(CallFrameBytes)
	if !bytes.Equal(out, make([]byte, CallFrameBytes)) {
		t.Fatal("flush must re-prime the cushion")
	}
}

func TestPlaybackBufferOverflowPolicies(t *testing.T) {
	// Cap 10 ms = 1920 bytes.
	oldest := NewPlaybackBuffer(10, OverflowDropOldest, 0)
	oldest.Enqueue(frameOf(1, 1920))
	oldest.Enqueue(frameOf(2, 1920))
	if oldest.Len() != 1920 || oldest.Take(1)[0] != 2 {
		t.Fatal("drop-oldest must keep the newest bytes")
	}
	dropNew := NewPlaybackBuffer(10, OverflowDropNew, 0)
	dropNew.Enqueue(frameOf(1, 1920))
	dropNew.Enqueue(frameOf(2, 1920))
	if dropNew.Len() != 1920 || dropNew.Take(1)[0] != 1 {
		t.Fatal("drop-new must keep the oldest bytes")
	}
}
