package download

// ID3/cover tagging of finished downloads (Music163bot-Go
// tagging/tagging.go mechanism, re-implemented; audit
// 2026-12-13 item 32): title/artist frames plus embedded
// cover art resized to fit 320x320, with a no-cover retry
// when the cover cannot be fetched/decoded (the source's
// Write fallback). Pure Go ID3v2.3 — no new dependency; the
// 163key marker is NetEase-specific and is not ported, a
// TXXX frame carries the Parlay track id instead.
//
// Only MP3 files are tagged (ID3 is an MP3 container tag);
// other formats keep their bytes untouched.

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"parlay/backend-go/internal/model"
)

// id3TextFrame builds one ID3v2.3 text frame (UTF-16 with BOM,
// encoding byte 1 — the widest player support for non-ASCII
// titles).
func id3TextFrame(id, text string) []byte {
	if text == "" {
		return nil
	}
	units := utf16.Encode([]rune(text))
	payload := make([]byte, 0, 3+2*len(units))
	payload = append(payload, 1, 0xff, 0xfe) // UTF-16LE BOM
	for _, u := range units {
		payload = binary.LittleEndian.AppendUint16(payload, u)
	}
	return id3Frame(id, payload)
}

func id3Frame(id string, payload []byte) []byte {
	out := make([]byte, 0, 10+len(payload))
	out = append(out, id...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(payload)))
	out = append(out, 0, 0) // flags
	return append(out, payload...)
}

// id3CoverFrame builds the APIC frame (front cover, JPEG).
func id3CoverFrame(jpegData []byte) []byte {
	if len(jpegData) == 0 {
		return nil
	}
	payload := []byte{0} // ISO-8859-1 description encoding
	payload = append(payload, "image/jpeg"...)
	payload = append(payload, 0, 3, 0) // mime NUL, picture type 3 (front), empty description NUL
	payload = append(payload, jpegData...)
	return id3Frame("APIC", payload)
}

// buildID3 renders the full ID3v2.3 tag for a track.
func buildID3(track model.Track, coverJPEG []byte) []byte {
	var frames []byte
	frames = append(frames, id3TextFrame("TIT2", track.Title)...)
	frames = append(frames, id3TextFrame("TPE1", track.Artist)...)
	if track.ID != "" {
		// TXXX: encoding, description NUL, value — all UTF-16.
		var payload []byte
		payload = append(payload, 1, 0xff, 0xfe)
		for _, u := range utf16.Encode([]rune("PARLAY_ID")) {
			payload = binary.LittleEndian.AppendUint16(payload, u)
		}
		payload = append(payload, 0, 0, 0xff, 0xfe)
		for _, u := range utf16.Encode([]rune(track.ID)) {
			payload = binary.LittleEndian.AppendUint16(payload, u)
		}
		frames = append(frames, id3Frame("TXXX", payload)...)
	}
	frames = append(frames, id3CoverFrame(coverJPEG)...)
	if len(frames) == 0 {
		return nil
	}
	// Header: "ID3" v2.3.0, no flags, synchsafe size.
	size := len(frames)
	header := []byte{'I', 'D', '3', 3, 0, 0,
		byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f),
		byte(size >> 7 & 0x7f), byte(size & 0x7f)}
	return append(header, frames...)
}

// stripID3v2 returns data without a leading ID3v2 tag.
func stripID3v2(data []byte) []byte {
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return data
	}
	size := int(data[6]&0x7f)<<21 | int(data[7]&0x7f)<<14 |
		int(data[8]&0x7f)<<7 | int(data[9]&0x7f)
	end := 10 + size
	if data[5]&0x10 != 0 { // footer present
		end += 10
	}
	if end > len(data) {
		return data
	}
	return data[end:]
}

// resizeCoverJPEG decodes a cover image and re-encodes it as
// JPEG fitted inside 320x320 (Music163 ResizeCover size;
// aspect preserved, no letterbox padding — APIC art is shown
// as-is by players). Bilinear sampling, stdlib only.
func resizeCoverJPEG(data []byte) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cover decode: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("cover decode: empty image")
	}
	scale := 320.0 / float64(max(w, h))
	if scale >= 1 {
		// Already small: still normalise to JPEG.
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	nw, nh := max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := float64(y) / scale
		y0 := int(sy)
		y1 := min(y0+1, h-1)
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := float64(x) / scale
			x0 := int(sx)
			x1 := min(x0+1, w-1)
			fx := sx - float64(x0)
			c00 := color.RGBAModel.Convert(img.At(b.Min.X+x0, b.Min.Y+y0)).(color.RGBA)
			c10 := color.RGBAModel.Convert(img.At(b.Min.X+x1, b.Min.Y+y0)).(color.RGBA)
			c01 := color.RGBAModel.Convert(img.At(b.Min.X+x0, b.Min.Y+y1)).(color.RGBA)
			c11 := color.RGBAModel.Convert(img.At(b.Min.X+x1, b.Min.Y+y1)).(color.RGBA)
			lerp := func(a, bb, c, d uint8) uint8 {
				top := float64(a)*(1-fx) + float64(bb)*fx
				bot := float64(c)*(1-fx) + float64(d)*fx
				return uint8(top*(1-fy) + bot*fy + 0.5)
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: lerp(c00.R, c10.R, c01.R, c11.R),
				G: lerp(c00.G, c10.G, c01.G, c11.G),
				B: lerp(c00.B, c10.B, c01.B, c11.B),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fetchCoverJPEG gets the track cover: the backend's cached
// thumbnail file first, else the thumbnail URL (bounded
// fetch). Any failure is an error the caller falls back from.
func fetchCoverJPEG(ctx context.Context, track model.Track) ([]byte, error) {
	if track.ThumbnailPath != "" {
		if data, err := os.ReadFile(track.ThumbnailPath); err == nil && len(data) > 0 {
			return resizeCoverJPEG(data)
		}
	}
	url := strings.TrimSpace(track.Thumbnail)
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return nil, fmt.Errorf("no cover source")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cover fetch HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return resizeCoverJPEG(data)
}

// tagMP3File writes the ID3 tag onto an MP3 file in place
// (atomic temp+rename). Cover failure retries without cover
// (Music163 Write fallback); a file with no title/artist/id
// is left untouched.
func tagMP3File(ctx context.Context, path string, track model.Track) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cover, coverErr := fetchCoverJPEG(ctx, track)
	if coverErr != nil {
		cover = nil
	}
	tag := buildID3(track, cover)
	if tag == nil {
		return nil
	}
	audio := stripID3v2(data)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tag-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(tag); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(audio); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
