package livevoice

import (
	"encoding/binary"
	"math"
	"testing"
)

func pcmOf(samples ...int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(s))
	}
	return out
}

func samplesOf(pcm []byte) []int16 {
	out := make([]int16, len(pcm)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return out
}

func TestResamplerCaptureDownsample(t *testing.T) {
	// 480 stereo frames (10 ms at 48 kHz) of constant value ->
	// 160 mono samples at 16 kHz.
	frame := Pcm48kFrame{PCM: make([]byte, CallFrameBytes)}
	for i := 0; i < 960; i++ {
		binary.LittleEndian.PutUint16(frame.PCM[2*i:], uint16(int16(1000)))
	}
	chunk := Resampler{}.CaptureTo(frame, 16000, 1)
	if chunk.Rate != 16000 || chunk.Channels != 1 {
		t.Fatalf("chunk format = %d Hz %d ch", chunk.Rate, chunk.Channels)
	}
	if len(chunk.PCM) != 320 {
		t.Fatalf("chunk bytes = %d, want 320 (160 samples)", len(chunk.PCM))
	}
	for _, s := range samplesOf(chunk.PCM) {
		// 1000/32768*32767 truncates to 999 (Parlay's NumPy
		// decode/encode scales, kept exactly).
		if s != 999 {
			t.Fatalf("sample = %d, want 999", s)
		}
	}
}

func TestResamplerReplyUpsample(t *testing.T) {
	// 240 mono samples at 24 kHz (10 ms) -> 480 stereo frames.
	chunk := AudioChunk{PCM: make([]byte, 480), Rate: 24000, Channels: 1}
	for i := 0; i < 240; i++ {
		neg := int16(-500)
		binary.LittleEndian.PutUint16(chunk.PCM[2*i:], uint16(neg))
	}
	frame := Resampler{}.ToCall(chunk)
	if len(frame.PCM) != CallFrameBytes {
		t.Fatalf("frame bytes = %d, want %d", len(frame.PCM), CallFrameBytes)
	}
	for _, s := range samplesOf(frame.PCM) {
		if s != -499 {
			t.Fatalf("sample = %d, want -499", s)
		}
	}
}

func TestResamplerSameFormatPassthrough(t *testing.T) {
	in := AudioChunk{PCM: pcmOf(1, -2, 3), Rate: 16000, Channels: 1}
	out := Resampler{}.Convert(in, 16000, 1)
	if len(out.PCM) != len(in.PCM) {
		t.Fatalf("passthrough changed length %d -> %d", len(in.PCM), len(out.PCM))
	}
	for i, s := range samplesOf(out.PCM) {
		if s != samplesOf(in.PCM)[i] {
			t.Fatalf("sample %d changed", i)
		}
	}
}

func TestResamplerOddByteAndClipping(t *testing.T) {
	// Odd trailing byte is dropped, not a panic.
	in := AudioChunk{PCM: append(pcmOf(100), 0xFF), Rate: 48000, Channels: 1}
	out := Resampler{}.Convert(in, 16000, 1)
	if len(out.PCM)%2 != 0 {
		t.Fatalf("odd output length %d", len(out.PCM))
	}
	// Downmix averages channels: (32767 + -32768)/2 truncates
	// toward zero.
	stereo := AudioChunk{PCM: pcmOf(32767, -32768), Rate: 48000, Channels: 2}
	mono := Resampler{}.Convert(stereo, 48000, 1)
	got := samplesOf(mono.PCM)
	if len(got) != 1 || math.Abs(float64(got[0])) > 1 {
		t.Fatalf("downmix = %v, want ~0", got)
	}
}

func TestResamplerEndpointsPreserved(t *testing.T) {
	// Linear interpolation spans [0, n-1]: first and last
	// samples survive a rate change.
	in := AudioChunk{PCM: pcmOf(0, 1000, 2000, 3000), Rate: 16000, Channels: 1}
	out := samplesOf(Resampler{}.Convert(in, 48000, 1).PCM)
	if out[0] != 0 || out[len(out)-1] != 2999 {
		t.Fatalf("endpoints = %d..%d, want 0..2999", out[0], out[len(out)-1])
	}
}
