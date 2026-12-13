package library

// Library browse + tag preview + maintain/retag preview-apply
// (port group B item 14; sources: music-bot flows/library_actions.py
// /library browse + tag preview + selected-field edit,
// maintenance.py /maintain toggles with scoped preview + 2h
// expiry + refuse-apply-if-changed + exact previewed values,
// retagger.py /retag library-wide preview/confirm/stop).
//
// Parlay adaptation: the library is the index (downloads) plus
// the imported-library root (Artist/Album/files, item 16). A
// preview computes proposed tags per file from, in order: the
// index entry, the file's own tags, the Artist/Album path, and
// the "Artist - Title" filename shape. Maintain = fill missing
// fields only (or replace, per toggle); retag = replace managed
// fields library-wide from the same proposal source. Apply
// refuses when any previewed file changed on disk (size/mtime
// fingerprint), applies exactly the previewed values, then
// refreshes index entries.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/uds"
)

// browseTrack is one library track row.
type browseTrack struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	Album     string `json:"album,omitempty"`
	Source    string `json:"source,omitempty"`
	FilePath  string `json:"file_path"`
	SizeBytes int64  `json:"size_bytes"`
	FileID    string `json:"file_id,omitempty"` // cached Telegram file_id, when known
	Tags      *Tags  `json:"tags,omitempty"`
}

// browseAlbum groups tracks by artist+album.
type browseAlbum struct {
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Tracks int    `json:"tracks"`
	Bytes  int64  `json:"bytes"`
}

// libraryTracks merges index entries and library-root files into
// one deduped (by path) track list. Index metadata wins; root
// files not in the index get path-derived metadata + a stable
// lib: id.
func (s *Service) libraryTracks() []browseTrack {
	byPath := map[string]*browseTrack{}
	var order []string
	add := func(t browseTrack) {
		if t.FilePath == "" {
			return
		}
		if existing, ok := byPath[t.FilePath]; ok {
			// Index metadata wins, path-derived fills gaps
			// (album especially: index entries carry none).
			if existing.Album == "" {
				existing.Album = t.Album
			}
			if existing.Artist == "" {
				existing.Artist = t.Artist
			}
			return
		}
		cp := t
		byPath[t.FilePath] = &cp
		order = append(order, t.FilePath)
	}
	cache := s.songCache()
	for _, e := range s.index.Search("") {
		t := browseTrack{
			ID: e.ID, Title: e.Title, Artist: e.Artist,
			Source: e.Source, FilePath: e.FilePath, SizeBytes: e.SizeBytes,
		}
		if c, ok := cache.Get(e.ID); ok {
			t.FileID = c.FileID
			t.Album = c.Album
		}
		add(t)
	}
	root := s.libraryDir()
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !isAudioFile(path) {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		artist, album := "", ""
		if len(parts) >= 3 {
			artist, album = parts[0], parts[1]
		} else if len(parts) == 2 {
			artist = parts[0]
		}
		title := TitleFromFilename(filepath.Base(path))
		if a, t := splitArtistTitle(title); artist == "" && a != "" {
			artist, title = a, t
		}
		add(browseTrack{
			ID: "lib:" + rel, Title: title, Artist: artist, Album: album,
			Source: "library", FilePath: path, SizeBytes: info.Size(),
		})
		return nil
	})
	out := make([]browseTrack, 0, len(order))
	for _, p := range order {
		out = append(out, *byPath[p])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Artist != out[j].Artist {
			return out[i].Artist < out[j].Artist
		}
		if out[i].Album != out[j].Album {
			return out[i].Album < out[j].Album
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// titleFromFilename strips extension + leading track number
// ("03 - Gerua.flac" -> "Gerua", music-bot _title_from_filename).
func TitleFromFilename(name string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	trimmed := strings.TrimLeft(base, "0123456789")
	if trimmed != base {
		trimmed = strings.TrimLeft(trimmed, " .-_")
		if trimmed != "" {
			return trimmed
		}
	}
	return base
}

// splitArtistTitle splits "Artist - Title".
func splitArtistTitle(s string) (artist, title string) {
	if a, t, ok := strings.Cut(s, " - "); ok {
		return strings.TrimSpace(a), strings.TrimSpace(t)
	}
	return "", s
}

func matchQuery(t browseTrack, q string) bool {
	if q == "" {
		return true
	}
	hay := strings.ToLower(t.Artist + " " + t.Album + " " + t.Title)
	for _, word := range strings.Fields(strings.ToLower(q)) {
		if !strings.Contains(hay, word) {
			return false
		}
	}
	return true
}

// handleBrowse implements library.browse {query?, limit?}:
// albums + tracks (music-bot /library [name]).
func (s *Service) handleBrowse(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	limit := body.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var tracks []browseTrack
	albumMap := map[string]*browseAlbum{}
	var albumOrder []string
	for _, t := range s.libraryTracks() {
		if !matchQuery(t, body.Query) {
			continue
		}
		key := t.Artist + "\x00" + t.Album
		ab, ok := albumMap[key]
		if !ok {
			ab = &browseAlbum{Artist: t.Artist, Album: t.Album}
			albumMap[key] = ab
			albumOrder = append(albumOrder, key)
		}
		ab.Tracks++
		ab.Bytes += t.SizeBytes
		if len(tracks) < limit {
			tracks = append(tracks, t)
		}
	}
	albums := make([]browseAlbum, 0, len(albumOrder))
	for _, k := range albumOrder {
		albums = append(albums, *albumMap[k])
	}
	if tracks == nil {
		tracks = []browseTrack{}
	}
	return map[string]any{
		"albums": albums, "tracks": tracks,
		"library_dir": s.libraryDir(),
	}, nil
}

// handleTags implements library.tags {id|path}: tag preview for
// one track (music-bot /library tag preview).
func (s *Service) handleTags(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	track, ok := s.findTrack(body.ID, body.Path)
	if !ok {
		return nil, uds.NewHandlerError(uds.ErrNotFound, "no such library track")
	}
	tags, err := ReadTags(track.FilePath)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	track.Tags = &tags
	return map[string]any{
		"track": track, "tags": tags,
		"writable": tagWritable(track.FilePath),
		"proposed": s.proposeTags(track, tags),
	}, nil
}

func (s *Service) findTrack(id, path string) (browseTrack, bool) {
	for _, t := range s.libraryTracks() {
		if (id != "" && t.ID == id) || (path != "" && t.FilePath == path) {
			return t, true
		}
	}
	return browseTrack{}, false
}

// proposeTags builds the proposal for one file: existing tags
// first, then index/path/filename metadata for the gaps.
func (s *Service) proposeTags(t browseTrack, current Tags) Tags {
	proposed := current
	if proposed.Title == "" {
		proposed.Title = t.Title
	}
	if proposed.Artist == "" {
		proposed.Artist = t.Artist
	}
	if proposed.Album == "" {
		proposed.Album = t.Album
	}
	if proposed.AlbumArtist == "" {
		proposed.AlbumArtist = proposed.Artist
	}
	return proposed
}

// proposeTagsRetag is the retag proposal: index/path metadata
// wins over current tags (retagger.py force-retag from canonical
// metadata); fields with no canonical source keep current values.
func (s *Service) proposeTagsRetag(t browseTrack, current Tags) Tags {
	proposed := current
	if t.Title != "" {
		proposed.Title = t.Title
	}
	if t.Artist != "" {
		proposed.Artist = t.Artist
		proposed.AlbumArtist = t.Artist
	}
	if t.Album != "" {
		proposed.Album = t.Album
	}
	return proposed
}

// --- maintain / retag preview-apply ------------------------------

type previewFile struct {
	Path        string   `json:"path"`
	Title       string   `json:"title"`
	Current     Tags     `json:"current"`
	Proposed    Tags     `json:"proposed"`
	Changes     []string `json:"changes"`
	Unsupported bool     `json:"unsupported,omitempty"`
	size        int64
	mtime       int64
}

type tagPreview struct {
	ID        string
	Kind      string // maintain | retag
	Scope     string // user/chat scope key
	Files     []previewFile
	ExpiresAt time.Time
}

const previewTTL = 2 * time.Hour // maintenance.py 2h expiry

func newPreviewID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// buildPreview computes the preview for maintain (fill/replace
// toggles) or retag (replace all managed fields).
func (s *Service) buildPreview(kind, query string, fields map[string]bool, replace bool) *tagPreview {
	p := &tagPreview{
		ID: newPreviewID(), Kind: kind,
		ExpiresAt: time.Now().Add(previewTTL),
	}
	for _, t := range s.libraryTracks() {
		if !matchQuery(t, query) {
			continue
		}
		current, err := ReadTags(t.FilePath)
		if err != nil {
			continue
		}
		proposal := s.proposeTags(t, current)
		if kind == "retag" {
			proposal = s.proposeTagsRetag(t, current)
		}
		proposed := current
		var changes []string
		for _, field := range tagFieldNames {
			if fields != nil && !fields[field] {
				continue
			}
			want := proposal.get(field)
			if want == "" {
				continue
			}
			if kind == "maintain" && !replace && current.get(field) != "" {
				continue // fill-only
			}
			if current.get(field) != want {
				proposed.set(field, want)
				changes = append(changes, field)
			}
		}
		if len(changes) == 0 {
			continue
		}
		st, err := os.Stat(t.FilePath)
		if err != nil {
			continue
		}
		p.Files = append(p.Files, previewFile{
			Path: t.FilePath, Title: t.Title,
			Current: current, Proposed: proposed, Changes: changes,
			Unsupported: !tagWritable(t.FilePath),
			size:        st.Size(), mtime: st.ModTime().UnixNano(),
		})
	}
	return p
}

func (s *Service) storePreview(p *tagPreview, scope string) {
	p.Scope = scope
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.previews == nil {
		s.previews = map[string]*tagPreview{}
	}
	// Opportunistic expiry sweep.
	now := time.Now()
	for id, old := range s.previews {
		if now.After(old.ExpiresAt) {
			delete(s.previews, id)
		}
	}
	s.previews[p.ID] = p
}

func previewResponse(p *tagPreview) map[string]any {
	files := p.Files
	if files == nil {
		files = []previewFile{}
	}
	unsupported := 0
	for _, f := range files {
		if f.Unsupported {
			unsupported++
		}
	}
	return map[string]any{
		"preview_id": p.ID, "kind": p.Kind,
		"files": files, "count": len(files),
		"unsupported": unsupported,
		"expires_at":  p.ExpiresAt.Unix(),
	}
}

type previewRequest struct {
	Query   string          `json:"query"`
	Fields  map[string]bool `json:"fields"`
	Replace bool            `json:"replace"`
	Scope   string          `json:"scope"`
}

func (s *Service) handleMaintainPreview(_ context.Context, req uds.Request) (any, error) {
	var body previewRequest
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	p := s.buildPreview("maintain", body.Query, body.Fields, body.Replace)
	s.storePreview(p, body.Scope)
	return previewResponse(p), nil
}

func (s *Service) handleRetagPreview(_ context.Context, req uds.Request) (any, error) {
	var body previewRequest
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	p := s.buildPreview("retag", body.Query, body.Fields, true)
	s.storePreview(p, body.Scope)
	return previewResponse(p), nil
}

// applyPreview is the shared confirm path: scope check, expiry,
// changed-on-disk refusal, exact previewed values, index refresh.
func (s *Service) applyPreview(kind string, req uds.Request) (any, error) {
	var body struct {
		PreviewID string `json:"preview_id"`
		Scope     string `json:"scope"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	if body.PreviewID == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "preview_id is required")
	}
	s.previewMu.Lock()
	p, ok := s.previews[body.PreviewID]
	if ok {
		delete(s.previews, body.PreviewID)
	}
	s.previewMu.Unlock()
	if !ok || p.Kind != kind {
		return nil, uds.NewHandlerError(uds.ErrNotFound, "preview not found or already applied")
	}
	if time.Now().After(p.ExpiresAt) {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "preview expired; run preview again")
	}
	if p.Scope != "" && body.Scope != "" && p.Scope != body.Scope {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "preview belongs to another scope")
	}
	// Refuse apply if files changed on disk since preview
	// (maintenance.py).
	for _, f := range p.Files {
		st, err := os.Stat(f.Path)
		if err != nil || st.Size() != f.size || st.ModTime().UnixNano() != f.mtime {
			return nil, uds.NewHandlerError(uds.ErrBadRequest,
				fmt.Sprintf("file changed since preview: %s; run preview again", filepath.Base(f.Path)))
		}
	}
	applied, skipped := 0, 0
	var failures []string
	for _, f := range p.Files {
		if f.Unsupported {
			skipped++
			continue
		}
		if err := WriteTags(f.Path, f.Proposed); err != nil {
			failures = append(failures, filepath.Base(f.Path)+": "+err.Error())
			continue
		}
		applied++
		// Refresh the index entry's size; keep its title/artist
		// (index metadata is the canonical source retag proposes
		// from — overwriting it with stale tag values would
		// poison the next preview).
		if e, ok := s.index.GetByPath(f.Path); ok {
			s.index.Record(model.Track{
				ID: e.ID, Title: e.Title,
				Artist: e.Artist, Source: e.Source,
			}, f.Path, fileSize(f.Path))
		}
	}
	return map[string]any{
		"applied": applied, "skipped_unsupported": skipped,
		"failures": failures,
	}, nil
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func (s *Service) handleMaintainApply(_ context.Context, req uds.Request) (any, error) {
	return s.applyPreview("maintain", req)
}

func (s *Service) handleRetagApply(_ context.Context, req uds.Request) (any, error) {
	return s.applyPreview("retag", req)
}

// handleRetagStop drops a pending preview (retagger.py stop).
func (s *Service) handleRetagStop(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		PreviewID string `json:"preview_id"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	s.previewMu.Lock()
	_, ok := s.previews[body.PreviewID]
	delete(s.previews, body.PreviewID)
	s.previewMu.Unlock()
	return map[string]any{"stopped": ok}, nil
}
