package download

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"parlay/backend-go/internal/model"
)

// oggPage builds one OGG page with the given serial/body and a
// correct CRC.
func oggPage(serial uint32, seq uint32, body []byte) []byte {
	page := []byte("OggS")
	page = append(page, 0, 0)               // version, header type
	page = append(page, make([]byte, 8)...) // granule
	page = binary.LittleEndian.AppendUint32(page, serial)
	page = binary.LittleEndian.AppendUint32(page, seq)
	page = append(page, 0, 0, 0, 0) // CRC placeholder
	// Segment table: 255-byte chunks + remainder.
	var segs []byte
	for n := len(body); ; {
		if n >= 255 {
			segs = append(segs, 255)
			n -= 255
		} else {
			segs = append(segs, byte(n))
			break
		}
	}
	page = append(page, byte(len(segs)))
	page = append(page, segs...)
	page = append(page, body...)
	binary.LittleEndian.PutUint32(page[22:26], oggCRC(page))
	return page
}

func vorbisIDBody() []byte {
	body := []byte{1, 'v', 'o', 'r', 'b', 'i', 's'}
	body = binary.LittleEndian.AppendUint32(body, 0)     // version
	body = append(body, 2)                               // channels
	body = binary.LittleEndian.AppendUint32(body, 44100) // rate
	body = append(body, make([]byte, 12)...)             // bitrates
	body = append(body, 0xb8, 1)                         // blocksizes + framing
	return body
}

func TestRepairOGGUnifiesSerialAndCRC(t *testing.T) {
	p1 := oggPage(111, 0, vorbisIDBody())
	p2 := oggPage(999, 1, []byte("audio-data"))
	// Damage p2's CRC too.
	p2[22] ^= 0xff
	stream := append(append([]byte{}, p1...), p2...)
	repaired, err := repairOGG(stream)
	if err != nil {
		t.Fatalf("repairOGG: %v", err)
	}
	if len(repaired) != len(stream) {
		t.Fatalf("len %d != %d", len(repaired), len(stream))
	}
	second := repaired[len(p1):]
	if got := binary.LittleEndian.Uint32(second[14:18]); got != 111 {
		t.Fatalf("serial = %d, want 111", got)
	}
	stored := binary.LittleEndian.Uint32(second[22:26])
	check := append([]byte{}, second...)
	clear(check[22:26])
	if oggCRC(check) != stored {
		t.Fatal("page CRC does not verify after repair")
	}
	// Already-valid stream is byte-identical.
	valid := append(append([]byte{}, p1...), oggPage(111, 1, []byte("x"))...)
	again, err := repairOGG(valid)
	if err != nil || !bytes.Equal(again, valid) {
		t.Fatalf("valid stream changed: %v", err)
	}
	if _, err := repairOGG([]byte("not ogg at all, plain bytes here")); err == nil {
		t.Fatal("garbage stream must error")
	}
}

func TestProcessSpotifyOGGDecryptAndRepair(t *testing.T) {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	plain := append(append([]byte{}, oggPage(7, 0, vorbisIDBody())...),
		oggPage(7, 1, []byte("spotify-audio"))...)
	// Simulate the damaged Spotify header: zero the first
	// page's capture/identification fields the patch rebuilds.
	damaged := append([]byte{}, plain...)
	clear(damaged[0:4])
	clear(damaged[26:35])
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	encrypted := make([]byte, len(damaged))
	cipher.NewCTR(block, spotifyAudioIV).XORKeyStream(encrypted, damaged)

	out, err := processSpotifyOGG(encrypted, hex.EncodeToString(key))
	if err != nil {
		t.Fatalf("processSpotifyOGG: %v", err)
	}
	if !bytes.HasPrefix(out, []byte("OggS")) {
		t.Fatal("repaired stream must start with OggS")
	}
	if !bytes.Contains(out, []byte("\x01vorbis")) {
		t.Fatal("vorbis identification not rebuilt")
	}
	if !bytes.Contains(out, []byte("spotify-audio")) {
		t.Fatal("audio body lost")
	}
	if _, err := processSpotifyOGG(encrypted, "zz"); err == nil {
		t.Fatal("bad hex key must error")
	}
}

func TestTagMP3FileWritesID3AndCover(t *testing.T) {
	dir := t.TempDir()
	// Cover: 640x480 JPEG on disk as the cached thumbnail.
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for y := 0; y < 480; y++ {
		for x := 0; x < 640; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 40, B: 40, A: 255})
		}
	}
	var coverBuf bytes.Buffer
	if err := jpeg.Encode(&coverBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	coverPath := filepath.Join(dir, "cover.jpg")
	if err := os.WriteFile(coverPath, coverBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	mp3 := filepath.Join(dir, "song.mp3")
	audio := []byte{0xff, 0xfb, 0x90, 0x00, 1, 2, 3, 4}
	if err := os.WriteFile(mp3, audio, 0o644); err != nil {
		t.Fatal(err)
	}
	track := model.Track{ID: "yt:abc", Title: "Gerua", Artist: "Arijit Singh",
		ThumbnailPath: coverPath}
	if err := tagMP3File(context.Background(), mp3, track); err != nil {
		t.Fatalf("tagMP3File: %v", err)
	}
	data, err := os.ReadFile(mp3)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("ID3")) {
		t.Fatal("no ID3 header")
	}
	for _, want := range []string{"TIT2", "TPE1", "APIC", "TXXX", "image/jpeg"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Fatalf("tag missing %s", want)
		}
	}
	if !bytes.HasSuffix(data, audio) {
		t.Fatal("audio bytes not preserved after tag")
	}
	// Embedded cover is a JPEG fitted in 320x320.
	apic := bytes.Index(data, []byte("APIC"))
	jpegAt := bytes.Index(data[apic:], []byte{0xff, 0xd8})
	if jpegAt < 0 {
		t.Fatal("no embedded JPEG")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data[apic+jpegAt:]))
	if err != nil {
		t.Fatalf("embedded cover decode: %v", err)
	}
	if cfg.Width > 320 || cfg.Height > 320 {
		t.Fatalf("cover %dx%d exceeds 320x320", cfg.Width, cfg.Height)
	}
	// Re-tagging replaces the tag instead of stacking it.
	if err := tagMP3File(context.Background(), mp3, track); err != nil {
		t.Fatal(err)
	}
	data2, _ := os.ReadFile(mp3)
	if strings.Count(string(data2), "TIT2") != 1 {
		t.Fatal("re-tag stacked a second ID3 tag")
	}
}

func TestTagMP3FileNoCoverFallback(t *testing.T) {
	dir := t.TempDir()
	mp3 := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(mp3, []byte{0xff, 0xfb, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	track := model.Track{ID: "yt:x", Title: "No Cover", Artist: "Someone",
		Thumbnail: "https://127.0.0.1:1/cover.jpg"}
	if err := tagMP3File(context.Background(), mp3, track); err != nil {
		t.Fatalf("tagMP3File without cover: %v", err)
	}
	data, _ := os.ReadFile(mp3)
	if !bytes.Contains(data, []byte("TIT2")) || bytes.Contains(data, []byte("APIC")) {
		t.Fatal("expected title-only tag without APIC")
	}
}
