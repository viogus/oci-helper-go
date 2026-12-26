package handler

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	ociclient "github.com/viogus/oci-helper-go/internal/oci"
)

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		entries, err := os.ReadDir(s.cfg.KeysDir)
		if err != nil {
			s.apiErr(w, r, "read keys dir: ", err)
			return
		}
		var keys []map[string]interface{}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".pem") {
				continue
			}
			info, infoErr := e.Info()
			if infoErr != nil || info == nil {
				continue
			}
			keys = append(keys, map[string]interface{}{
				"name": e.Name(),
				"size": info.Size(),
				"time": info.ModTime().Format("2006-01-02 15:04"),
			})
		}
		if keys == nil {
			keys = []map[string]interface{}{}
		}
		jsonOK(w, keys)

	case http.MethodPost:
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			s.apiErr(w, r, "parse multipart: ", err)
			return
		}
		files := r.MultipartForm.File["files"]
		if len(files) == 0 {
			jsonErr(w, "no files uploaded (field name: files)")
			return
		}
		var saved []string
		for _, fh := range files {
			if !strings.HasSuffix(strings.ToLower(fh.Filename), ".pem") {
				jsonErr(w, "only .pem files allowed: "+fh.Filename)
				return
			}
			// sanitize: base name only, reject "." / ".."
			name := filepath.Base(fh.Filename)
			if name == "" || name == "." || name == ".." {
				jsonErr(w, "invalid key filename")
				return
			}
			dst := filepath.Join(s.cfg.KeysDir, name)
			src, err := fh.Open()
			if err != nil {
				s.apiErr(w, r, "open upload: ", err)
				return
			}
			out, err := os.CreateTemp(s.cfg.KeysDir, ".key-*.tmp")
			if err != nil {
				src.Close()
				if os.IsPermission(err) {
					jsonErr(w, fmt.Sprintf("permission denied writing key file — check that %s is writable", s.cfg.KeysDir))
				} else {
					s.apiErr(w, r, "create file: ", err)
				}
				return
			}
			tmpPath := out.Name()
			if err := out.Chmod(0600); err != nil {
				out.Close()
				_ = os.Remove(tmpPath)
				src.Close()
				s.apiErr(w, r, "chmod file: ", err)
				return
			}
			if _, err := io.Copy(out, src); err != nil {
				out.Close()
				_ = os.Remove(tmpPath)
				src.Close()
				s.apiErr(w, r, "write file: ", err)
				return
			}
			out.Close()
			src.Close()
			if err := os.Rename(tmpPath, dst); err != nil {
				_ = os.Remove(tmpPath)
				s.apiErr(w, r, "finalize file: ", err)
				return
			}
			ociclient.PurgePEMCache(dst)
			saved = append(saved, name)
		}
		s.audit(0, "keys:upload", strings.Join(saved, ","), r)
		jsonOK(w, map[string]interface{}{"saved": saved})

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleKeyByID(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/keys/")
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, `/\`+"\x00") || !strings.HasSuffix(strings.ToLower(name), ".pem") {
		jsonErr(w, "invalid key name")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		path := filepath.Join(s.cfg.KeysDir, name)
		if err := os.Remove(path); err != nil {
			s.apiErr(w, r, "delete key: ", err)
			return
		}
		ociclient.PurgePEMCache(path)
		s.audit(0, "keys:delete", name, r)
		jsonOK(w, map[string]string{"status": "ok"})
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}
