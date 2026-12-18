package download

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// publishStaged atomically claims each output name without replacing anything.
// Keep the owned staging tree until every file and response path is verified.
// On failure the caller can recover the originals; no half-published result
// gets reported as a completed download.
func publishStaged(data map[string]any, staging, dest string, movedPath func(string, string)) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	stagedRel, err := filepath.Rel(dest, staging)
	if err != nil || !filepath.IsLocal(stagedRel) || stagedRel == "." {
		return fmt.Errorf("invalid download staging directory")
	}
	moved := map[string]string{}
	links := map[string]string{}
	defer func() {
		if err != nil {
			for link, src := range links {
				a, ae := root.Lstat(link)
				b, be := root.Lstat(src)
				if ae == nil && be == nil && os.SameFile(a, b) {
					_ = root.Remove(link)
				}
			}
		}
	}()
	err = filepath.WalkDir(staging, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("not a regular download: %s", d.Name())
		}
		rel, e := filepath.Rel(staging, path)
		if e != nil {
			return e
		}
		if first, _, _ := strings.Cut(rel, string(filepath.Separator)); first == ".jobs" {
			return errors.New("reserved download directory")
		}
		if e = root.MkdirAll(filepath.Dir(rel), 0755); e != nil {
			return e
		}
		ext := filepath.Ext(rel)
		base := strings.TrimSuffix(rel, ext)
		src := filepath.Join(stagedRel, rel)
		for n := 0; ; n++ {
			name := rel
			if n > 0 {
				name = fmt.Sprintf("%s (%d)%s", base, n, ext)
			}
			e = root.Link(src, name)
			if errors.Is(e, fs.ErrExist) {
				continue
			}
			if e != nil {
				return e
			}
			links[name] = src
			moved[path] = filepath.Join(dest, name)
			return nil
		}
	})
	if err != nil {
		return err
	}
	var rewrite func(any) (any, error)
	rewrite = func(v any) (any, error) {
		switch t := v.(type) {
		case string:
			if to, ok := moved[t]; ok {
				return to, nil
			}
			if strings.HasPrefix(t, staging+string(filepath.Separator)) {
				return nil, fmt.Errorf("provider reported missing staged output %q", filepath.Base(t))
			}
		case map[string]any:
			for k, item := range t {
				u, e := rewrite(item)
				if e != nil {
					return nil, e
				}
				t[k] = u
			}
		case []any:
			for i, item := range t {
				u, e := rewrite(item)
				if e != nil {
					return nil, e
				}
				t[i] = u
			}
		case []string:
			for i, item := range t {
				u, e := rewrite(item)
				if e != nil {
					return nil, e
				}
				t[i] = u.(string)
			}
		}
		return v, nil
	}
	if _, err = rewrite(data); err != nil {
		return err
	}
	if movedPath != nil {
		for from, to := range moved {
			movedPath(from, to)
		}
	}
	return nil
}
