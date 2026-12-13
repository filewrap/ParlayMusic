package upload

// Web upload front (port group B item 16; source: music-bot
// src/upload_web.py, audit version token-authed). One drop page
// + streamed multipart POST into the watched folder: the body
// streams to .incoming/<id> and is renamed into place only when
// complete, so the watcher can never grab a half-received file.
//
// Auth: Bearer <PARLAY_UPLOAD_TOKEN> when a token is configured;
// without one, loopback callers only (upload_web.py's original
// "publish to LAN at most" rule, enforced instead of advised).

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const uploadIndexHTML = `<!doctype html>
<html lang="en"><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Parlay upload</title>
<style>:root{color-scheme:light dark;font-family:system-ui,sans-serif}
body{display:grid;place-items:center;min-height:100dvh;margin:0}
main{width:min(420px,92vw);text-align:center}
#drop{border:2px dashed gray;border-radius:14px;padding:3rem 1rem;cursor:pointer}
#msg{min-height:1.4em;margin-top:.8rem}</style>
<main><h1>Drop an album</h1>
<div id="drop">drop a .zip here<br><small>or click to pick a file</small></div>
<input id="file" type="file" hidden accept=".zip,audio/*">
<p id="msg"></p>
<small>tagging &amp; status happen bot-side — watch Telegram</small></main>
<script>
const drop=document.getElementById('drop'),pick=document.getElementById('file'),msg=document.getElementById('msg');
drop.onclick=()=>pick.click();
pick.onchange=()=>pick.files[0]&&send(pick.files[0]);
['dragover','dragenter'].forEach(t=>drop.addEventListener(t,e=>{e.preventDefault()}));
drop.addEventListener('drop',e=>{e.preventDefault();const f=e.dataTransfer.files[0];if(f)send(f)});
function send(file){
  const token=localStorage.getItem('parlay-upload-token')||prompt('Upload token (blank if none)')||'';
  localStorage.setItem('parlay-upload-token',token);
  const form=new FormData();form.append('file',file);
  msg.textContent='uploading '+file.name+'…';
  fetch('/upload',{method:'POST',body:form,headers:token?{'Authorization':'Bearer '+token}:{}})
    .then(async r=>{msg.textContent=r.ok?'✓ received — processing status arrives in Telegram':'✗ '+(await r.text())})
    .catch(e=>{msg.textContent='✗ upload failed: '+e});
}
</script></html>`

func (s *Service) webUploadEnabled() bool { return true }

func (s *Service) uploadToken() string {
	if s.deps != nil && s.deps.Config != nil {
		return strings.TrimSpace(s.deps.Config.Backend.UploadToken)
	}
	return ""
}

// authorized: token match when configured, else loopback only.
func (s *Service) authorized(r *http.Request) bool {
	token := s.uploadToken()
	if token != "" {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Mount registers GET /upload + POST /upload on mux.
func (s *Service) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /upload", s.handleIndex)
	mux.HandleFunc("POST /upload", s.handleWebUpload)
}

func (s *Service) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) && s.uploadToken() != "" {
		// The page itself prompts for the token; serving it
		// unauthenticated leaks nothing (no data on it).
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, uploadIndexHTML)
}

func (s *Service) handleWebUpload(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized: Bearer upload token required (or loopback)", http.StatusUnauthorized)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		http.Error(w, "multipart form upload expected", http.StatusBadRequest)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "multipart form upload expected", http.StatusBadRequest)
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, "bad multipart body", http.StatusBadRequest)
			return
		}
		if part.FileName() == "" {
			continue
		}
		// unquote + basename: an encoded slash cannot
		// reintroduce a path (upload_web.py).
		name := filepath.Base(part.FileName())
		if unq, uerr := url.PathUnescape(name); uerr == nil {
			name = filepath.Base(unq)
		}
		ext := strings.ToLower(filepath.Ext(name))
		if name == "" || (ext != ".zip" && !isAudioName(name)) {
			http.Error(w, "only .zip or a single audio file", http.StatusBadRequest)
			return
		}
		dir := s.uploadDir()
		incoming := filepath.Join(dir, incomingDir)
		if err := os.MkdirAll(incoming, 0o755); err != nil {
			http.Error(w, "upload dir unavailable", http.StatusInternalServerError)
			return
		}
		tmp := filepath.Join(incoming, newID())
		out, err := os.Create(tmp)
		if err != nil {
			http.Error(w, "upload dir unavailable", http.StatusInternalServerError)
			return
		}
		received, copyErr := io.Copy(out, io.LimitReader(part, s.maxBytes()+1))
		out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			http.Error(w, "upload failed", http.StatusInternalServerError)
			return
		}
		if received > s.maxBytes() {
			_ = os.Remove(tmp)
			http.Error(w, "file exceeds upload size cap", http.StatusRequestEntityTooLarge)
			return
		}
		dest := filepath.Join(dir, name)
		if _, err := os.Stat(dest); err == nil {
			dest = filepath.Join(dir, newID()+"-"+name)
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			http.Error(w, "upload failed", http.StatusInternalServerError)
			return
		}
		log.Printf("upload: web upload received %s (%d bytes)", filepath.Base(dest), received)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "name": filepath.Base(dest),
		})
		return
	}
	http.Error(w, "no file in request", http.StatusBadRequest)
}

func isAudioName(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".flac", ".m4a", ".mp3", ".ogg", ".opus", ".wav":
		return true
	}
	return false
}
