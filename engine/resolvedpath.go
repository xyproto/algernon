package engine

import (
	"net/http"
	"path/filepath"

	"github.com/xyproto/algernon/utils"
)

func resolvedURLPath(root, filename string) (string, bool) {
	if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = resolvedRoot
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(filename)
	if err != nil {
		return "", false
	}
	resolvedAbs, err := filepath.Abs(resolved)
	if err != nil || !utils.WithinDir(rootAbs, resolvedAbs) {
		return "", false
	}
	rel, err := filepath.Rel(rootAbs, resolvedAbs)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	if rel == "." {
		return "/", true
	}
	return "/" + filepath.ToSlash(rel), true
}

func (ac *Config) accessStatus(w http.ResponseWriter, req *http.Request, urlpath string) int {
	if ac.hideDotfiles && hasDotSegment(urlpath) {
		return http.StatusNotFound
	}
	if ac.perm == nil {
		return 0
	}
	pathReq := *req
	pathURL := *req.URL
	pathURL.Path = urlpath
	pathURL.RawPath = ""
	pathReq.URL = &pathURL
	if ac.permissionRejected(w, &pathReq) {
		return http.StatusForbidden
	}
	return 0
}

func (ac *Config) resolvedAccessStatus(w http.ResponseWriter, req *http.Request, root, filename string) int {
	urlpath, ok := resolvedURLPath(root, filename)
	if !ok {
		return 0
	}
	return ac.accessStatus(w, req, urlpath)
}

func (ac *Config) refuse(w http.ResponseWriter, req *http.Request, status int) {
	if status == http.StatusForbidden && ac.perm != nil {
		ac.perm.DenyFunction()(w, req)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}
