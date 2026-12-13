package download

// Spotify OGG decrypt + header repair (TgMusicBot
// downloader/spotify_dl.go + utils/ogg.go mechanism,
// re-implemented; audit 2026-12-13 item 31).
//
// A Spotify CDN audio file is AES-128-CTR encrypted with the
// per-track audio key and the fixed IV below (the librespot
// constant). After decryption the first OGG pages still carry
// zeroed/damaged header fields (capture pattern, granule,
// serial, vorbis identification), so players reject the file
// until the header is rebuilt and every page's serial + CRC
// are repaired.
//
// Parlay's Spotify download today is YouTube-sourced (no CDN
// key ever reaches this package), so the decrypt half is the
// ready mechanism for a CDN source, and the repair half is
// wired into finishFile for any .ogg download whose pages are
// damaged. Nothing here claims Spotify bytes Parlay did not
// fetch.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// spotifyAudioIV is the fixed AES-CTR IV of Spotify CDN audio.
var spotifyAudioIV = []byte{
	0x72, 0xe0, 0x67, 0xfb, 0xdd, 0xcb, 0xcf, 0x77,
	0xeb, 0xe8, 0xbc, 0x64, 0x3f, 0x63, 0x0d, 0x93,
}

// decryptSpotifyOGG decrypts Spotify CDN audio bytes with the
// hex audio key (16 bytes). The key is never logged.
func decryptSpotifyOGG(data []byte, hexKey string) ([]byte, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, fmt.Errorf("spotify ogg: invalid hex key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("spotify ogg: %w", err)
	}
	out := make([]byte, len(data))
	cipher.NewCTR(block, spotifyAudioIV).XORKeyStream(out, data)
	return out, nil
}

// processSpotifyOGG is decrypt + repair, the TgMusicBot
// processSpotify tail.
func processSpotifyOGG(encrypted []byte, hexKey string) ([]byte, error) {
	decrypted, err := decryptSpotifyOGG(encrypted, hexKey)
	if err != nil {
		return nil, err
	}
	return repairOGG(decrypted)
}

// oggCRCTable is the OGG CRC32 table (polynomial 0x04c11db7,
// init 0, no input/output reflection — not the IEEE CRC).
var oggCRCTable [256]uint32

func init() {
	for i := 0; i < 256; i++ {
		r := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		oggCRCTable[i] = r
	}
}

func oggCRC(page []byte) uint32 {
	var crc uint32
	for _, b := range page {
		crc = (crc << 8) ^ oggCRCTable[byte(crc>>24)^b]
	}
	return crc
}

// rebuildSpotifyHeader patches the damaged header fields of a
// decrypted Spotify OGG in place (TgMusicBot rebuildOGG patch
// table): capture patterns, zeroed granule/serial, the vorbis
// identification header (2ch, 44100 Hz, 320 kbps nominal).
// Only applied when the stream does not already start with a
// valid OggS + vorbis/Opus identification page.
func rebuildSpotifyHeader(data []byte) {
	if len(data) < 72 {
		return
	}
	if bytes.HasPrefix(data, []byte("OggS")) &&
		(bytes.Contains(data[:min(len(data), 128)], []byte("\x01vorbis")) ||
			bytes.Contains(data[:min(len(data), 128)], []byte("OpusHead"))) {
		return // header already intact
	}
	patches := []struct {
		offset int
		data   []byte
	}{
		{0, []byte("OggS")},
		{6, make([]byte, 10)},
		{26, []byte{0x01, 0x1e, 0x01, 'v', 'o', 'r', 'b', 'i', 's'}},
		{39, []byte{0x02}},
		{40, []byte{0x44, 0xac, 0x00, 0x00}},
		{48, []byte{0x00, 0xe2, 0x04, 0x00}},
		{56, []byte{0xb8, 0x01}},
		{58, []byte("OggS")},
		{62, make([]byte, 10)},
	}
	for _, p := range patches {
		copy(data[p.offset:], p.data)
	}
}

// repairOGG rebuilds the Spotify header when damaged, then
// walks every OGG page unifying the stream serial to the
// first page's and recomputing each page CRC (TgMusicBot
// RepairOGG). A stream with no complete page is an error; a
// trailing partial page is dropped rather than emitted
// corrupt.
func repairOGG(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("spotify ogg: empty stream")
	}
	out := make([]byte, len(data))
	copy(out, data)
	rebuildSpotifyHeader(out)

	var serial uint32
	pages := 0
	pos := 0
	for pos+27 <= len(out) {
		if string(out[pos:pos+4]) != "OggS" {
			break
		}
		segments := int(out[pos+26])
		if pos+27+segments > len(out) {
			break
		}
		body := 0
		for _, s := range out[pos+27 : pos+27+segments] {
			body += int(s)
		}
		pageLen := 27 + segments + body
		if pos+pageLen > len(out) {
			break
		}
		page := out[pos : pos+pageLen]
		if pages == 0 {
			serial = binary.LittleEndian.Uint32(page[14:18])
		}
		binary.LittleEndian.PutUint32(page[14:18], serial)
		clear(page[22:26])
		binary.LittleEndian.PutUint32(page[22:26], oggCRC(page))
		pages++
		pos += pageLen
	}
	if pages == 0 {
		return nil, errors.New("spotify ogg: no complete OGG page")
	}
	return out[:pos], nil
}

// repairOGGFile repairs an .ogg file in place when its pages
// need it. Best effort for finishFile: a file that is already
// valid is left byte-identical, and any failure leaves the
// original untouched.
func repairOGGFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	repaired, err := repairOGG(data)
	if err != nil {
		return err
	}
	if bytes.Equal(repaired, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ogg-repair-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(repaired); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
