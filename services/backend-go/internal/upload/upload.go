// Package upload is the upload/import intake (port group B
// item 16; sources: music-bot src/uploads.py watched folder,
// src/upload_web.py web upload, src/upload_import.py identify +
// file, upload_choices keep-original vs identify-and-tag).
//
// The owner drops a .zip, a folder, or a loose audio file into
// the upload dir (or POSTs it to the token-gated web endpoint,
// which lands in the same folder); the poll watcher stages it
// under .extracted/<id>/ once its size is stable across two
// ticks, records a pending import in the store (survives
// restart), and emits UploadPending so the core can ask
// keep-original vs identify-and-tag. Rejected entries (bad zip,
// caps, no audio) park in .rejected/ — never chewed twice.
//
// Identify ladder (upload_import.py, first rung that resolves):
//  1. streaming URL in the comment tag -> resolver.ResolveLink
//  2. artist + album text tags -> Deezer album search
//  3. filename-consensus artist + entry name as album
//  4. entry name as "Artist - Album", then "Album - Artist"
//
// Manual match (/import <id> <url|deezer-id>) bypasses the ladder.
// Filing: Artist/Album under the library root, canonical
// filenames, tags written (mp3/flac), sidecars (art/cue/log/lrc/
// playlist) move with the album, index records every track.
package upload

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

const (
	pollInterval    = 5 * time.Second // uploads.py POLL_SECS
	defaultMaxBytes = 2 << 30         // 2 GiB per entry after extraction
	extractedDir    = ".extracted"
	rejectedDir     = ".rejected"
	incomingDir     = ".incoming"
)

// sidecarExts move with the album (audit item 16: artwork /
// booklet / CUE / LOG / LRC / playlist).
var sidecarExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".cue": true, ".log": true, ".lrc": true, ".m3u": true,
	".m3u8": true, ".pdf": true, ".txt": true,
}

func classify(name string) string {
	base := filepath.Base(name)
	if strings.HasPrefix(base, ".") {
		return "skip"
	}
	ext := strings.ToLower(filepath.Ext(base))
	if library.IsAudioFile(base) {
		return "audio"
	}
	if sidecarExts[ext] {
		return "sidecar"
	}
	return "skip"
}

// Pending is one staged upload awaiting keep/identify/manual.
type Pending struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	StagingDir string   `json:"staging_dir"`
	Audio      []string `json:"audio"` // relative to StagingDir
	Sidecars   []string `json:"sidecars,omitempty"`
	Skipped    []string `json:"skipped,omitempty"`
	Status     string   `json:"status"` // pending | imported | rejected
	CreatedAt  int64    `json:"created_at"`
	Note       string   `json:"note,omitempty"`
}

// Service owns the intake.
type Service struct {
	deps *app.Deps
}

func NewService(d *app.Deps) *Service { return &Service{deps: d} }

// Register registers upload.* UDS actions and starts the watcher.
func Register(s *uds.Server, d *app.Deps) {
	svc := NewService(d)
	s.Register("upload.pending", svc.handlePending)
	s.Register("upload.keep", svc.handleKeep)
	s.Register("upload.identify", svc.handleIdentify)
	s.Register("upload.import", svc.handleImport)
	s.Register("upload.reject", svc.handleReject)
	s.Register("upload.status", svc.handleStatus)
	go svc.watchLoop(context.Background())
}

func (s *Service) uploadDir() string {
	if s.deps != nil && s.deps.Config != nil &&
		strings.TrimSpace(s.deps.Config.Backend.UploadDir) != "" {
		return s.deps.Config.Backend.UploadDir
	}
	data := "data"
	if s.deps != nil && s.deps.Config != nil && s.deps.Config.Backend.DataDir != "" {
		data = s.deps.Config.Backend.DataDir
	}
	return filepath.Join(data, "uploads")
}

func (s *Service) maxBytes() int64 {
	if s.deps != nil && s.deps.Config != nil && s.deps.Config.Backend.UploadMaxBytes > 0 {
		return s.deps.Config.Backend.UploadMaxBytes
	}
	return defaultMaxBytes
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- pending store ------------------------------------------------

func (s *Service) savePending(p Pending) error {
	if s.deps == nil || s.deps.Store == nil {
		return fmt.Errorf("upload store unavailable")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.deps.Store.KVPut(store.BucketUploads, p.ID, raw)
}

func (s *Service) getPending(id string) (Pending, bool) {
	if s.deps == nil || s.deps.Store == nil {
		return Pending{}, false
	}
	raw, found, err := s.deps.Store.KVGet(store.BucketUploads, id)
	if err != nil || !found {
		return Pending{}, false
	}
	var p Pending
	if json.Unmarshal(raw, &p) != nil {
		return Pending{}, false
	}
	return p, true
}

func (s *Service) listPending() []Pending {
	if s.deps == nil || s.deps.Store == nil {
		return nil
	}
	all, err := s.deps.Store.KVList(store.BucketUploads)
	if err != nil {
		return nil
	}
	var out []Pending
	for _, raw := range all {
		var p Pending
		if json.Unmarshal(raw, &p) == nil && p.Status == "pending" {
			// Pending uploads survive restart; a staging dir
			// that vanished is reported, not silently dropped.
			if _, err := os.Stat(p.StagingDir); err != nil {
				p.Note = "staging dir missing"
			}
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// --- watcher (uploads.py watch_loop) ------------------------------

func entrySize(path string) (int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if !st.IsDir() {
		return st.Size(), nil
	}
	var total int64
	err = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// scanStable is uploads.py _scan_stable: entries whose size
// matched the previous tick are ready; first sighting never is.
func scanStable(dir string, prev map[string]int64) (ready []string, sizes map[string]int64) {
	sizes = map[string]int64{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, sizes
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		size, err := entrySize(path)
		if err != nil {
			continue
		}
		sizes[e.Name()] = size
		if prev[e.Name()] == size {
			ready = append(ready, path)
		}
	}
	return ready, sizes
}

func (s *Service) watchLoop(ctx context.Context) {
	dir := s.uploadDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("upload: cannot create %s: %v", dir, err)
		return
	}
	log.Printf("upload: watching %s for local uploads", dir)
	prev := map[string]int64{}
	stuck := map[string]bool{}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ready, sizes := scanStable(dir, prev)
			prev = sizes
			for _, path := range ready {
				name := filepath.Base(path)
				if stuck[name] {
					continue
				}
				p, err := s.processEntry(path)
				delete(prev, name)
				if _, serr := os.Stat(path); serr == nil {
					stuck[name] = true
				}
				if err != nil {
					log.Printf("upload: intake %s rejected: %v", name, err)
					s.emit("UploadRejected", map[string]any{
						"name": name, "error": err.Error(),
					})
					continue
				}
				log.Printf("upload: intake %s: %d audio staged as %s", name, len(p.Audio), p.ID)
				s.emit("UploadPending", map[string]any{
					"id": p.ID, "name": p.Name, "audio": len(p.Audio),
				})
			}
		}
	}
}

func (s *Service) emit(event string, data map[string]any) {
	if s.deps != nil && s.deps.Server != nil {
		s.deps.Server.Emit(event, 0, data)
	}
}

// processEntry stages one ready entry (uploads.py _process_entry):
// zip -> extract audio+sidecars, folder -> move, loose audio ->
// move. Failure parks the entry in .rejected/.
func (s *Service) processEntry(path string) (Pending, error) {
	dir := s.uploadDir()
	name := filepath.Base(path)
	id := newID()
	staging := filepath.Join(dir, extractedDir, id)
	p := Pending{ID: id, Name: name, StagingDir: staging,
		Status: "pending", CreatedAt: time.Now().Unix()}

	fail := func(err error) (Pending, error) {
		_ = os.RemoveAll(staging)
		rejected := filepath.Join(dir, rejectedDir)
		if mkErr := os.MkdirAll(rejected, 0o755); mkErr == nil {
			dest := filepath.Join(rejected, name)
			if _, serr := os.Stat(dest); serr == nil {
				dest = filepath.Join(rejected, newID()+"-"+name)
			}
			_ = os.Rename(path, dest)
		}
		return Pending{}, err
	}

	st, err := os.Stat(path)
	if err != nil {
		return Pending{}, err
	}
	switch {
	case st.IsDir():
		if err := s.inventoryTree(path, &p); err != nil {
			return fail(err)
		}
		if len(p.Audio) == 0 {
			return fail(fmt.Errorf("no audio files inside"))
		}
		if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
			return fail(err)
		}
		if err := os.Rename(path, staging); err != nil {
			return fail(err)
		}
	case isZip(path):
		if err := os.MkdirAll(staging, 0o755); err != nil {
			return fail(err)
		}
		if err := s.unpackZip(path, staging, &p); err != nil {
			return fail(err)
		}
		if len(p.Audio) == 0 {
			return fail(fmt.Errorf("no audio files inside"))
		}
		_ = os.Remove(path)
	case classify(name) == "audio":
		if st.Size() > s.maxBytes() {
			return fail(fmt.Errorf("size cap exceeded"))
		}
		if err := os.MkdirAll(staging, 0o755); err != nil {
			return fail(err)
		}
		if err := os.Rename(path, filepath.Join(staging, name)); err != nil {
			return fail(err)
		}
		p.Audio = []string{name}
	default:
		return fail(fmt.Errorf("not a zip, folder, or audio file"))
	}
	if err := s.savePending(p); err != nil {
		return Pending{}, err
	}
	return p, nil
}

func isZip(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 4)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return head[0] == 'P' && head[1] == 'K' && head[2] == 3 && head[3] == 4
}

// inventoryTree fills p from an on-disk tree with cap checks
// (uploads.py _inventory_tree).
func (s *Service) inventoryTree(root string, p *Pending) error {
	var total int64
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		switch classify(rel) {
		case "audio":
			total += info.Size()
			if info.Size() > s.maxBytes() || total > s.maxBytes() {
				return fmt.Errorf("size cap exceeded at %s", rel)
			}
			p.Audio = append(p.Audio, rel)
		case "sidecar":
			p.Sidecars = append(p.Sidecars, rel)
		default:
			p.Skipped = append(p.Skipped, rel)
		}
		return nil
	})
}

// unpackZip extracts audio+sidecar members with zip-slip and
// streamed-size caps (uploads.py _unpack_zip: sizes enforced on
// actual bytes, a lying header cannot smuggle a bomb).
func (s *Service) unpackZip(zipPath, staging string, p *Pending) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("bad zip: %w", err)
	}
	defer r.Close()
	absStaging, err := filepath.Abs(staging)
	if err != nil {
		return err
	}
	var total int64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		kind := classify(f.Name)
		if kind == "skip" {
			p.Skipped = append(p.Skipped, f.Name)
			continue
		}
		dest := filepath.Join(absStaging, f.Name)
		if dest != absStaging && !strings.HasPrefix(dest, absStaging+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in zip: %s", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(dest)
		if err != nil {
			rc.Close()
			return err
		}
		limit := s.maxBytes() - total
		written, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
		out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if written > limit {
			return fmt.Errorf("size cap exceeded at %s", f.Name)
		}
		total += written
		rel, _ := filepath.Rel(absStaging, dest)
		if kind == "audio" {
			p.Audio = append(p.Audio, rel)
		} else {
			p.Sidecars = append(p.Sidecars, rel)
		}
	}
	return nil
}

// --- identify + file (upload_import.py) ---------------------------

var linkInTagsRe = regexp.MustCompile(`(?i)https?://[^\s'"]*(?:tidal\.com|deezer\.com|open\.spotify\.com|music\.apple\.com|shazam\.com)[^\s'"]*`)

// identify runs the ladder; returns canonical artist/album +
// Deezer id ("" when only text identity resolved).
func (s *Service) identify(ctx context.Context, p Pending) (artist, album, deezerID string, err error) {
	// Signals from tags.
	var tagArtist, tagAlbum string
	for _, rel := range p.Audio {
		tags, terr := library.ReadTags(filepath.Join(p.StagingDir, rel))
		if terr != nil {
			continue
		}
		if m := linkInTagsRe.FindString(tags.Comment); m != "" {
			if c, rerr := resolver.ResolveLink(ctx, m); rerr == nil {
				return c.Artist, firstNonEmpty(c.Title, tagAlbum), c.DeezerID, nil
			}
		}
		if tagArtist == "" {
			tagArtist = firstNonEmpty(tags.AlbumArtist, tags.Artist)
		}
		if tagAlbum == "" {
			tagAlbum = tags.Album
		}
	}
	if tagArtist != "" && tagAlbum != "" {
		id, _ := resolver.DeezerFind(ctx, "album", tagArtist, tagAlbum)
		return tagArtist, tagAlbum, id, nil
	}
	// Filename-consensus artist + entry name as album.
	if a := consensusArtist(p); a != "" {
		albumName := stripExt(p.Name)
		if tagAlbum != "" {
			albumName = tagAlbum
		}
		id, _ := resolver.DeezerFind(ctx, "album", a, albumName)
		return a, albumName, id, nil
	}
	// Entry name both ways.
	name := stripExt(p.Name)
	if a, t, ok := strings.Cut(name, " - "); ok {
		if id, found := resolver.DeezerFind(ctx, "album", strings.TrimSpace(a), strings.TrimSpace(t)); found {
			return strings.TrimSpace(a), strings.TrimSpace(t), id, nil
		}
		if id, found := resolver.DeezerFind(ctx, "album", strings.TrimSpace(t), strings.TrimSpace(a)); found {
			return strings.TrimSpace(t), strings.TrimSpace(a), id, nil
		}
		// No Deezer hit either way: file under the first reading
		// rather than refusing the import outright.
		return strings.TrimSpace(a), strings.TrimSpace(t), "", nil
	}
	if tagArtist != "" {
		return tagArtist, firstNonEmpty(tagAlbum, name), "", nil
	}
	return "", "", "", fmt.Errorf("could not identify %q: no tag link, no artist/album tags, no filename consensus; use /import %s <url|deezer-id>", p.Name, p.ID)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func stripExt(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// consensusArtist: the artist most staged filenames agree on
// ("NN. Artist - Title" shape).
func consensusArtist(p Pending) string {
	counts := map[string]int{}
	for _, rel := range p.Audio {
		base := library.TitleFromFilename(filepath.Base(rel))
		// TitleFromFilename strips the number; the raw base may
		// still carry "Artist - Title".
		raw := stripExt(filepath.Base(rel))
		_ = base
		if a, _, ok := strings.Cut(raw, " - "); ok {
			a = strings.TrimLeft(strings.TrimSpace(a), "0123456789 .-_")
			if a != "" {
				counts[a]++
			}
		}
	}
	best, bestN := "", 0
	for a, n := range counts {
		if n > bestN {
			best, bestN = a, n
		}
	}
	if bestN >= 2 || (bestN == 1 && len(p.Audio) == 1) {
		return best
	}
	return ""
}

// sanitizePathComponent makes an artist/album safe as one path
// component (library/files.py _sanitize shape).
func sanitizePathComponent(s string) string {
	s = strings.TrimSpace(s)
	replacer := strings.NewReplacer(
		"/", "-", "\\", "-", ":", "-", "*", "-", "?", "-",
		"\"", "'", "<", "-", ">", "-", "|", "-", "\x00", "",
	)
	s = replacer.Replace(s)
	s = strings.Trim(s, ". ")
	if s == "" {
		return "Unknown"
	}
	return s
}

// fileIntoLibrary moves staged audio+sidecars into
// Artist/Album, optionally retagging (identify mode) or keeping
// originals byte-for-byte (keep mode). Index records each track.
func (s *Service) fileIntoLibrary(p Pending, artist, album string, retag bool) ([]string, error) {
	root := library.LibraryDirFor(s.deps)
	destDir := filepath.Join(root, sanitizePathComponent(artist), sanitizePathComponent(album))
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	var filed []string
	for i, rel := range p.Audio {
		src := filepath.Join(p.StagingDir, rel)
		tags, _ := library.ReadTags(src)
		title := firstNonEmpty(tags.Title, library.TitleFromFilename(filepath.Base(rel)))
		if a, t, ok := strings.Cut(title, " - "); ok && strings.EqualFold(a, artist) {
			title = t
		}
		ext := strings.ToLower(filepath.Ext(rel))
		name := filepath.Base(rel)
		if retag {
			trackNo := i + 1
			if n := trackNumberFromName(filepath.Base(rel)); n > 0 {
				trackNo = n
			}
			name = fmt.Sprintf("%02d - %s%s", trackNo, sanitizePathComponent(title), ext)
		}
		dest := filepath.Join(destDir, name)
		if _, err := os.Stat(dest); err == nil {
			dest = filepath.Join(destDir, newID()+"-"+name)
		}
		if err := moveFile(src, dest); err != nil {
			return filed, err
		}
		if retag {
			merged := tags
			merged.Title = title
			merged.Artist = firstNonEmpty(tags.Artist, artist)
			merged.AlbumArtist = artist
			merged.Album = album
			_ = library.WriteTags(dest, merged) // unsupported containers keep originals
		}
		st, _ := os.Stat(dest)
		var size int64
		if st != nil {
			size = st.Size()
		}
		library.SharedIndex().Record(model.Track{
			ID:     "lib:" + filepath.Join(sanitizePathComponent(artist), sanitizePathComponent(album), filepath.Base(dest)),
			Title:  title,
			Artist: artist,
			Album:  album,
			Source: "library",
		}, dest, size)
		filed = append(filed, dest)
	}
	for _, rel := range p.Sidecars {
		src := filepath.Join(p.StagingDir, rel)
		dest := filepath.Join(destDir, filepath.Base(rel))
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		_ = moveFile(src, dest)
	}
	_ = os.RemoveAll(p.StagingDir)
	return filed, nil
}

func trackNumberFromName(name string) int {
	n := 0
	for _, c := range name {
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
			continue
		}
		break
	}
	if n > 0 && n < 1000 {
		return n
	}
	return 0
}

func moveFile(src, dest string) error {
	if err := os.Rename(src, dest); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

// finishImport marks the pending record imported.
func (s *Service) finishImport(p Pending, note string) {
	p.Status = "imported"
	p.Note = note
	_ = s.savePending(p)
}

// --- UDS handlers --------------------------------------------------

func (s *Service) handlePending(_ context.Context, _ uds.Request) (any, error) {
	pending := s.listPending()
	if pending == nil {
		pending = []Pending{}
	}
	return map[string]any{"pending": pending, "upload_dir": s.uploadDir()}, nil
}

func (s *Service) handleStatus(_ context.Context, _ uds.Request) (any, error) {
	return map[string]any{
		"upload_dir":  s.uploadDir(),
		"library_dir": library.LibraryDirFor(s.deps),
		"pending":     len(s.listPending()),
		"max_bytes":   s.maxBytes(),
		"web_upload":  s.webUploadEnabled(),
	}, nil
}

func pendingArg(req uds.Request) (string, string, error) {
	var body struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return "", "", err
		}
	}
	return strings.TrimSpace(body.ID), strings.TrimSpace(body.URL), nil
}

func (s *Service) loadPendingArg(req uds.Request) (Pending, string, error) {
	id, url, err := pendingArg(req)
	if err != nil {
		return Pending{}, "", uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad upload request: %v", err))
	}
	if id == "" {
		return Pending{}, "", uds.NewHandlerError(uds.ErrBadRequest, "id is required")
	}
	p, ok := s.getPending(id)
	if !ok || p.Status != "pending" {
		return Pending{}, "", uds.NewHandlerError(uds.ErrNotFound, fmt.Sprintf("no pending upload %q", id))
	}
	return p, url, nil
}

// handleKeep: keep-original filing (upload_choices keep): file
// under tag/path artist+album without retagging.
func (s *Service) handleKeep(ctx context.Context, req uds.Request) (any, error) {
	p, _, err := s.loadPendingArg(req)
	if err != nil {
		return nil, err
	}
	artist, album := "Unknown Artist", stripExt(p.Name)
	for _, rel := range p.Audio {
		tags, terr := library.ReadTags(filepath.Join(p.StagingDir, rel))
		if terr == nil && (tags.Artist != "" || tags.Album != "") {
			artist = firstNonEmpty(tags.AlbumArtist, tags.Artist, artist)
			album = firstNonEmpty(tags.Album, album)
			break
		}
	}
	filed, err := s.fileIntoLibrary(p, artist, album, false)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	s.finishImport(p, "kept original")
	return map[string]any{"imported": len(filed), "artist": artist, "album": album, "files": filed}, nil
}

// handleIdentify: identify-and-tag filing.
func (s *Service) handleIdentify(ctx context.Context, req uds.Request) (any, error) {
	p, _, err := s.loadPendingArg(req)
	if err != nil {
		return nil, err
	}
	artist, album, deezerID, err := s.identify(ctx, p)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, err.Error())
	}
	filed, err := s.fileIntoLibrary(p, artist, album, true)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	s.finishImport(p, "identified")
	return map[string]any{
		"imported": len(filed), "artist": artist, "album": album,
		"deezer_id": deezerID, "files": filed,
	}, nil
}

// handleImport: manual match — /import <id> <url|deezer-id>
// (upload_import manual match). A bare numeric id is a Deezer
// album id; metadata comes from the cross-service resolver for
// URLs, else the entry name.
func (s *Service) handleImport(ctx context.Context, req uds.Request) (any, error) {
	p, ref, err := s.loadPendingArg(req)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "url or Deezer id is required")
	}
	artist, album, deezerID := "", "", ""
	if isAllDigits(ref) {
		deezerID = ref
		artist, album, _, _ = s.identify(ctx, p)
		if artist == "" {
			artist, album = "Unknown Artist", stripExt(p.Name)
		}
	} else {
		c, rerr := resolver.ResolveLink(ctx, ref)
		if rerr != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, rerr.Error())
		}
		artist, album, deezerID = c.Artist, c.Title, c.DeezerID
		if artist == "" {
			artist, album, _, _ = s.identify(ctx, p)
		}
	}
	filed, err := s.fileIntoLibrary(p, artist, album, true)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	s.finishImport(p, "manual match")
	return map[string]any{
		"imported": len(filed), "artist": artist, "album": album,
		"deezer_id": deezerID, "files": filed,
	}, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (s *Service) handleReject(_ context.Context, req uds.Request) (any, error) {
	p, _, err := s.loadPendingArg(req)
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(p.StagingDir)
	p.Status = "rejected"
	_ = s.savePending(p)
	return map[string]any{"rejected": true, "id": p.ID}, nil
}
