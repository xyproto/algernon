package engine

import (
	"net/http"
	"path/filepath"

	"github.com/xyproto/algernon/utils"
)

type servedDir struct {
	dir       string
	addDomain bool
}

func (ac *Config) recordServedDir(mux *http.ServeMux, handlePath, dir string, addDomain bool) {
	if ac.servedMux != mux {
		ac.servedMux = mux
		ac.servedDirs = make(map[string]servedDir)
	}
	ac.servedDirs[handlePath] = servedDir{dir, addDomain}
}

func requestWithPath(req *http.Request, urlpath string) *http.Request {
	pathReq := *req
	pathURL := *req.URL
	pathURL.Path = urlpath
	pathURL.RawPath = ""
	pathReq.URL = &pathURL
	return &pathReq
}

func (ac *Config) servedRoot(req *http.Request, urlpath string) (string, int) {
	if ac.servedMux == nil {
		return "", http.StatusNotFound
	}
	if ac.reverseProxyConfig != nil && ac.reverseProxyConfig.FindMatchingReverseProxy(urlpath) != nil {
		return "", http.StatusNotFound
	}
	_, pattern := ac.servedMux.Handler(requestWithPath(req, urlpath))
	served, ok := ac.servedDirs[pattern]
	if !ok {
		return "", http.StatusNotFound
	}
	if !served.addDomain {
		return served.dir, 0
	}
	domain, ok := domainDirectory(utils.GetDomain(req))
	if !ok {
		return "", http.StatusBadRequest
	}
	return filepath.Join(served.dir, domain), 0
}
