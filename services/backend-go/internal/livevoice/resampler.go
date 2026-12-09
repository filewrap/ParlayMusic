package livevoice

import (
	"encoding/binary"
	"math"
)

// Audio resampling and channel conversion (audio/resampler.py).
// Centralizes every sample-rate and channel conversion on the
// bridge so consumers stay format-agnostic. Linear interpolation,
// cheap and good enough for speech at these rates — the same
// math as Parlay's NumPy version, in pure Go:
//
//   - 48 kHz stereo call audio -> 16 kHz mono for Gemini input
//   - 24 kHz mono Gemini output -> 48 kHz stereo for playback
//   - general rate/channel changes for other consumers
//
// All PCM is S16LE.

// decodePCM converts S16LE bytes to float64 samples in [-1, 1].
// An odd trailing byte is dropped.
func decodePCM(pcm []byte) []float64 {
	if len(pcm)%2 == 1 {
		pcm = pcm[:len(pcm)-1]
	}
	out := make([]float64, len(pcm)/2)
	for i := range out {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
	}
	return out
}

// encodePCM converts float64 samples in [-1, 1] to S16LE bytes,
// clipped.
func encodePCM(samples []float64) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		if s > 1 {
			s = 1
		} else if s < -1 {
			s = -1
		}
		// Truncation toward zero, matching the NumPy astype cast.
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(s*32767.0)))
	}
	return out
}

// toChannels converts interleaved samples between channel counts.
func toChannels(samples []float64, srcCh, dstCh int) []float64 {
	if srcCh == dstCh {
		return samples
	}
	if srcCh < 1 {
		srcCh = 1
	}
	frames := len(samples) / srcCh
	if dstCh == 1 {
		// Downmix by averaging channels.
		out := make([]float64, frames)
		for f := 0; f < frames; f++ {
			sum := 0.0
			for c := 0; c < srcCh; c++ {
				sum += samples[f*srcCh+c]
			}
			out[f] = sum / float64(srcCh)
		}
		return out
	}
	// Mono (or downmixed mono) upmixed by duplication. The
	// general multi->multi case also goes through mono, exactly
	// like Parlay's _to_channels.
	mono := samples
	if srcCh != 1 {
		mono = toChannels(samples, srcCh, 1)
	}
	out := make([]float64, len(mono)*dstCh)
	for i, s := range mono {
		for c := 0; c < dstCh; c++ {
			out[i*dstCh+c] = s
		}
	}
	return out
}

// resampleRate linear-interpolates a mono signal from srcRate to
// dstRate. Sample positions span [0, n-1] inclusive (NumPy
// linspace), so the first and last samples are preserved.
func resampleRate(mono []float64, srcRate, dstRate int) []float64 {
	if srcRate == dstRate || len(mono) == 0 {
		return mono
	}
	duration := float64(len(mono)) / float64(srcRate)
	dstN := int(math.Round(duration * float64(dstRate)))
	if dstN <= 0 {
		return nil
	}
	out := make([]float64, dstN)
	if dstN == 1 {
		out[0] = mono[0]
		return out
	}
	last := float64(len(mono) - 1)
	for i := 0; i < dstN; i++ {
		pos := last * float64(i) / float64(dstN-1)
		lo := int(math.Floor(pos))
		hi := lo + 1
		if hi > len(mono)-1 {
			hi = len(mono) - 1
		}
		frac := pos - float64(lo)
		out[i] = mono[lo]*(1-frac) + mono[hi]*frac
	}
	return out
}

// Resampler is a stateless converter between rate/channel
// formats.
type Resampler struct{}

// Convert converts a chunk to the requested rate and channel
// count.
func (Resampler) Convert(chunk AudioChunk, dstRate, dstChannels int) AudioChunk {
	if chunk.Rate == dstRate && chunk.Channels == dstChannels {
		return chunk
	}
	samples := decodePCM(chunk.PCM)
	if len(samples) == 0 {
		return AudioChunk{PCM: nil, Rate: dstRate, Channels: dstChannels}
	}
	// Convert to mono first for a single-rate interpolation, then
	// re-expand.
	mono := toChannels(samples, chunk.Channels, 1)
	mono = resampleRate(mono, chunk.Rate, dstRate)
	out := toChannels(mono, 1, dstChannels)
	return AudioChunk{PCM: encodePCM(out), Rate: dstRate, Channels: dstChannels}
}

// CaptureTo down-converts a 48 kHz stereo call frame for a
// consumer.
func (r Resampler) CaptureTo(frame Pcm48kFrame, dstRate, dstChannels int) AudioChunk {
	return r.Convert(frame.AsChunk(), dstRate, dstChannels)
}

// ToCall up-converts provider audio to a 48 kHz stereo call
// frame.
func (r Resampler) ToCall(chunk AudioChunk) Pcm48kFrame {
	converted := r.Convert(chunk, CallRate, CallChannels)
	return Pcm48kFrame{PCM: converted.PCM}
}
