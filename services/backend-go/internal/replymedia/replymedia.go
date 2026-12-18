// Package replymedia ties an opaque Telegram track ID to a file in the
// backend data directory. Room snapshots never carry local filenames.
package replymedia

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"parlay/backend-go/internal/store"
)

var ErrInvalid = errors.New("invalid replied media path")

func relative(root, name string) (string, error) {
	if filepath.IsAbs(name) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		name, err = filepath.Rel(abs, name)
		if err != nil {
			return "", ErrInvalid
		}
	}
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." {
		return "", ErrInvalid
	}
	return filepath.Clean(name), nil
}

func Validate(root, name string) (string, error) {
	rel, err := relative(root, name)
	if err != nil {
		return "", err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	st, err := dir.Stat(rel)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", ErrInvalid
	}
	return rel, nil
}

func key(chat int64, id string) string { return fmt.Sprintf("%d:%s", chat, id) }

// Remember is used only by vc.play_file, after validation and a successful join.
func Remember(db *store.Store, chat int64, id, rel string) error {
	if db == nil || !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return ErrInvalid
	}
	return db.KVPut(store.BucketReplyMedia, key(chat, id), []byte(rel))
}

// Open rechecks both the room binding and filesystem boundary at playback time
// (including replay after a restart), not just when the request was queued.
func Open(db *store.Store, root string, chat int64, id string) (*os.File, error) {
	if db == nil {
		return nil, ErrInvalid
	}
	raw, ok, err := db.KVGet(store.BucketReplyMedia, key(chat, id))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, os.ErrNotExist
	}
	rel, err := Validate(root, string(raw))
	if err != nil {
		return nil, err
	}
	f, err := os.OpenInRoot(root, rel)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, ErrInvalid
	}
	return f, nil
}
