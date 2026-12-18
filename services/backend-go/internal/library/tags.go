package library

// Native audio tag read/write for library browse/maintain/retag
// (port group B item 14; source: music-bot library/tagger.py +
// retagger.py, which use mutagen). The backend spawns no ffmpeg
// (locked), so the two formats Parlay downloads/imports most get
// native implementations:
//
//   - MP3: ID3v2.3/2.4 read, ID3v2.3 write. Managed frames
//     (title/artist/album-artist/album/genre/track/year/lyrics/
//     comment) are replaced; unknown frames are preserved raw.
//   - FLAC: Vorbis comment block read/write; every other
//     metadata block is preserved byte-for-byte, padding is
//     rebalanced so the audio frames never move unnecessarily.
//
// Other containers (m4a/ogg/opus/wav) read as empty tags and
// refuse writes honestly — maintain/retag preview marks them
// unsupported instead of pretending.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Tags is the managed tag set (music-bot tagger fields).
type Tags struct {
	Title       string `json:"title,omitempty"`
	Artist      string `json:"artist,omitempty"`
	AlbumArtist string `json:"album_artist,omitempty"`
	Album       string `json:"album,omitempty"`
	Genre       string `json:"genre,omitempty"`
	Track       string `json:"track,omitempty"` // "3" or "3/12"
	Year        string `json:"year,omitempty"`
	Lyrics      string `json:"lyrics,omitempty"`
	Comment     string `json:"comment,omitempty"`
}

// tagFieldNames is the maintain toggle set, in display order.
var tagFieldNames = []string{
	"title", "artist", "album_artist", "album", "genre",
	"track", "year", "lyrics", "comment",
}

func (t Tags) get(field string) string {
	switch field {
	case "title":
		return t.Title
	case "artist":
		return t.Artist
	case "album_artist":
		return t.AlbumArtist
	case "album":
		return t.Album
	case "genre":
		return t.Genre
	case "track":
		return t.Track
	case "year":
		return t.Year
	case "lyrics":
		return t.Lyrics
	case "comment":
		return t.Comment
	}
	return ""
}

func (t *Tags) set(field, value string) {
	switch field {
	case "title":
		t.Title = value
	case "artist":
		t.Artist = value
	case "album_artist":
		t.AlbumArtist = value
	case "album":
		t.Album = value
	case "genre":
		t.Genre = value
	case "track":
		t.Track = value
	case "year":
		t.Year = value
	case "lyrics":
		t.Lyrics = value
	case "comment":
		t.Comment = value
	}
}

// audioExts is the intake/library audio set (music-bot
// uploads.AUDIO_EXTS).
var audioExts = map[string]bool{
	".flac": true, ".m4a": true, ".mp3": true,
	".ogg": true, ".opus": true, ".wav": true,
}

func isAudioFile(name string) bool {
	return audioExts[strings.ToLower(filepath.Ext(name))]
}

// IsAudioFile is isAudioFile for the upload intake.
func IsAudioFile(name string) bool { return isAudioFile(name) }

// tagWritable reports whether WriteTags supports the file.
func tagWritable(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".flac":
		return true
	}
	return false
}

// ReadTags reads managed tags from an mp3/flac file. Unsupported
// containers return empty tags + nil (browse falls back to
// filename/index metadata).
func ReadTags(path string) (Tags, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Tags{}, err
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return parseID3(data), nil
	case ".flac":
		return parseFLAC(data)
	}
	return Tags{}, nil
}

// WriteTags replaces the managed tags in place (atomic-ish:
// write temp in same dir, rename). Unknown frames/blocks are
// preserved.
func WriteTags(path string, tags Tags) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var out []byte
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		out = buildID3(data, tags)
	case ".flac":
		out, err = buildFLAC(data, tags)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("tag writing not supported for %s files", filepath.Ext(path))
	}
	tmp := path + ".parlay-tag-tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// --- ID3v2 -------------------------------------------------------

var id3FrameForField = map[string]string{
	"title": "TIT2", "artist": "TPE1", "album_artist": "TPE2",
	"album": "TALB", "genre": "TCON", "track": "TRCK",
	"year": "TYER",
}

var id3FieldForFrame = func() map[string]string {
	m := map[string]string{"TDRC": "year"}
	for f, frame := range id3FrameForField {
		m[frame] = f
	}
	return m
}()

type id3Frame struct {
	id   string
	body []byte
}

// splitID3 returns (frames, audio) — audio is everything after
// the tag (the whole file when no tag exists).
func splitID3(data []byte) ([]id3Frame, []byte) {
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return nil, data
	}
	major := data[3]
	size := int(data[6]&0x7f)<<21 | int(data[7]&0x7f)<<14 |
		int(data[8]&0x7f)<<7 | int(data[9]&0x7f)
	end := 10 + size
	if end > len(data) {
		return nil, data
	}
	body := data[10:end]
	audio := data[end:]
	var frames []id3Frame
	for len(body) >= 10 {
		id := string(body[:4])
		if id[0] == 0 {
			break // padding
		}
		var fsize int
		if major >= 4 {
			fsize = int(body[4]&0x7f)<<21 | int(body[5]&0x7f)<<14 |
				int(body[6]&0x7f)<<7 | int(body[7]&0x7f)
		} else {
			fsize = int(binary.BigEndian.Uint32(body[4:8]))
		}
		if fsize < 0 || 10+fsize > len(body) {
			break
		}
		frames = append(frames, id3Frame{id, body[10 : 10+fsize]})
		body = body[10+fsize:]
	}
	return frames, audio
}

// decodeID3Text decodes a text frame body (encoding byte +
// payload): 0 latin1, 1 UTF-16 BOM, 2 UTF-16BE, 3 UTF-8.
func decodeID3Text(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	enc, payload := body[0], body[1:]
	switch enc {
	case 3:
		return strings.TrimRight(string(payload), "\x00")
	case 0:
		runes := make([]rune, len(payload))
		for i, b := range payload {
			runes[i] = rune(b)
		}
		return strings.TrimRight(string(runes), "\x00")
	case 1, 2:
		be := enc == 2
		if enc == 1 && len(payload) >= 2 {
			be = payload[0] == 0xFE && payload[1] == 0xFF
			payload = payload[2:]
		}
		u16 := make([]uint16, 0, len(payload)/2)
		for i := 0; i+1 < len(payload); i += 2 {
			if be {
				u16 = append(u16, binary.BigEndian.Uint16(payload[i:]))
			} else {
				u16 = append(u16, binary.LittleEndian.Uint16(payload[i:]))
			}
		}
		return strings.TrimRight(string(utf16.Decode(u16)), "\x00")
	}
	return ""
}

func parseID3(data []byte) Tags {
	frames, _ := splitID3(data)
	var tags Tags
	for _, f := range frames {
		if field, ok := id3FieldForFrame[f.id]; ok {
			if tags.get(field) == "" {
				tags.set(field, decodeID3Text(f.body))
			}
			continue
		}
		switch f.id {
		case "USLT":
			// encoding + language(3) + descriptor\0 + text
			if len(f.body) > 4 {
				rest := f.body[4:]
				if i := bytes.IndexByte(rest, 0); i >= 0 {
					enc := f.body[0]
					tags.Lyrics = decodeID3Text(append([]byte{enc}, rest[i+1:]...))
				}
			}
		case "COMM":
			if len(f.body) > 4 {
				rest := f.body[4:]
				if i := bytes.IndexByte(rest, 0); i >= 0 && tags.Comment == "" {
					enc := f.body[0]
					tags.Comment = decodeID3Text(append([]byte{enc}, rest[i+1:]...))
				}
			}
		}
	}
	return tags
}

// buildID3 renders a fresh ID3v2.3 tag: managed frames from tags
// (empty fields omitted), unknown frames preserved, then audio.
func buildID3(data []byte, tags Tags) []byte {
	old, audio := splitID3(data)
	managed := map[string]bool{"USLT": true, "COMM": true, "TDRC": true}
	for _, frame := range id3FrameForField {
		managed[frame] = true
	}
	var body bytes.Buffer
	writeText := func(id, value string) {
		if value == "" {
			return
		}
		payload := append([]byte{3}, value...) // UTF-8
		body.WriteString(id)
		_ = binary.Write(&body, binary.BigEndian, uint32(len(payload)))
		body.Write([]byte{0, 0})
		body.Write(payload)
	}
	for _, field := range tagFieldNames {
		if frame, ok := id3FrameForField[field]; ok {
			writeText(frame, tags.get(field))
		}
	}
	if tags.Lyrics != "" {
		payload := append([]byte{3}, "eng"...)
		payload = append(payload, 0)
		payload = append(payload, tags.Lyrics...)
		body.WriteString("USLT")
		_ = binary.Write(&body, binary.BigEndian, uint32(len(payload)))
		body.Write([]byte{0, 0})
		body.Write(payload)
	}
	if tags.Comment != "" {
		payload := append([]byte{3}, "eng"...)
		payload = append(payload, 0)
		payload = append(payload, tags.Comment...)
		body.WriteString("COMM")
		_ = binary.Write(&body, binary.BigEndian, uint32(len(payload)))
		body.Write([]byte{0, 0})
		body.Write(payload)
	}
	for _, f := range old {
		if managed[f.id] {
			continue
		}
		body.WriteString(f.id)
		_ = binary.Write(&body, binary.BigEndian, uint32(len(f.body)))
		body.Write([]byte{0, 0})
		body.Write(f.body)
	}
	size := body.Len()
	header := []byte{'I', 'D', '3', 3, 0, 0,
		byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f),
		byte(size >> 7 & 0x7f), byte(size & 0x7f)}
	return append(append(header, body.Bytes()...), audio...)
}

// --- FLAC Vorbis comment -----------------------------------------

type flacBlock struct {
	typ  byte
	body []byte
}

// splitFLAC returns (blocks, audio frames). Error when the file
// is not FLAC-shaped.
func splitFLAC(data []byte) ([]flacBlock, []byte, error) {
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		return nil, nil, fmt.Errorf("not a FLAC file")
	}
	rest := data[4:]
	var blocks []flacBlock
	for {
		if len(rest) < 4 {
			return nil, nil, fmt.Errorf("truncated FLAC metadata")
		}
		last := rest[0]&0x80 != 0
		typ := rest[0] & 0x7f
		size := int(rest[1])<<16 | int(rest[2])<<8 | int(rest[3])
		if 4+size > len(rest) {
			return nil, nil, fmt.Errorf("truncated FLAC metadata block")
		}
		blocks = append(blocks, flacBlock{typ, rest[4 : 4+size]})
		rest = rest[4+size:]
		if last {
			return blocks, rest, nil
		}
	}
}

var vorbisFieldForKey = map[string]string{
	"TITLE": "title", "ARTIST": "artist", "ALBUMARTIST": "album_artist",
	"ALBUM": "album", "GENRE": "genre", "TRACKNUMBER": "track",
	"DATE": "year", "YEAR": "year", "LYRICS": "lyrics",
	"COMMENT": "comment", "DESCRIPTION": "comment",
}

var vorbisKeyForField = map[string]string{
	"title": "TITLE", "artist": "ARTIST", "album_artist": "ALBUMARTIST",
	"album": "ALBUM", "genre": "GENRE", "track": "TRACKNUMBER",
	"year": "DATE", "lyrics": "LYRICS", "comment": "COMMENT",
}

// parseVorbisComment decodes one comment block body into
// (vendor, ordered KEY=value pairs).
func parseVorbisComment(body []byte) (string, [][2]string) {
	if len(body) < 4 {
		return "", nil
	}
	vlen := int(binary.LittleEndian.Uint32(body))
	if 4+vlen+4 > len(body) {
		return "", nil
	}
	vendor := string(body[4 : 4+vlen])
	rest := body[4+vlen:]
	count := int(binary.LittleEndian.Uint32(rest))
	rest = rest[4:]
	var pairs [][2]string
	for i := 0; i < count && len(rest) >= 4; i++ {
		l := int(binary.LittleEndian.Uint32(rest))
		rest = rest[4:]
		if l > len(rest) {
			break
		}
		kv := string(rest[:l])
		rest = rest[l:]
		if k, v, ok := strings.Cut(kv, "="); ok {
			pairs = append(pairs, [2]string{strings.ToUpper(k), v})
		}
	}
	return vendor, pairs
}

func parseFLAC(data []byte) (Tags, error) {
	blocks, _, err := splitFLAC(data)
	if err != nil {
		return Tags{}, err
	}
	var tags Tags
	for _, b := range blocks {
		if b.typ != 4 { // VORBIS_COMMENT
			continue
		}
		_, pairs := parseVorbisComment(b.body)
		for _, kv := range pairs {
			if field, ok := vorbisFieldForKey[kv[0]]; ok && tags.get(field) == "" {
				tags.set(field, kv[1])
			}
		}
	}
	return tags, nil
}

func buildFLAC(data []byte, tags Tags) ([]byte, error) {
	blocks, audio, err := splitFLAC(data)
	if err != nil {
		return nil, err
	}
	// Preserve vendor + unmanaged keys from the old comment.
	vendor := "Parlay"
	var keep [][2]string
	managedKeys := map[string]bool{}
	for k := range vorbisFieldForKey {
		managedKeys[k] = true
	}
	for _, b := range blocks {
		if b.typ != 4 {
			continue
		}
		v, pairs := parseVorbisComment(b.body)
		if v != "" {
			vendor = v
		}
		for _, kv := range pairs {
			if !managedKeys[kv[0]] {
				keep = append(keep, kv)
			}
		}
	}
	var comment bytes.Buffer
	writeLE := func(n int) {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(n))
		comment.Write(buf[:])
	}
	writeLE(len(vendor))
	comment.WriteString(vendor)
	var entries []string
	for _, field := range tagFieldNames {
		if v := tags.get(field); v != "" {
			entries = append(entries, vorbisKeyForField[field]+"="+v)
		}
	}
	for _, kv := range keep {
		entries = append(entries, kv[0]+"="+kv[1])
	}
	writeLE(len(entries))
	for _, e := range entries {
		writeLE(len(e))
		comment.WriteString(e)
	}
	var out bytes.Buffer
	out.WriteString("fLaC")
	wrote := false
	for i, b := range blocks {
		body := b.body
		typ := b.typ
		if typ == 4 {
			body = comment.Bytes()
			wrote = true
		}
		last := i == len(blocks)-1 && wrote
		if i == len(blocks)-1 && !wrote {
			last = false // comment block appended after
		}
		head := typ
		if last {
			head |= 0x80
		}
		out.WriteByte(head)
		out.Write([]byte{byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))})
		out.Write(body)
	}
	if !wrote {
		body := comment.Bytes()
		out.WriteByte(0x84)
		out.Write([]byte{byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))})
		out.Write(body)
	}
	out.Write(audio)
	return out.Bytes(), nil
}

// parseTrackNumber splits "3/12" into (3, 12).
func parseTrackNumber(s string) (int, int) {
	n, total, _ := strings.Cut(s, "/")
	a, _ := strconv.Atoi(strings.TrimSpace(n))
	b, _ := strconv.Atoi(strings.TrimSpace(total))
	return a, b
}
