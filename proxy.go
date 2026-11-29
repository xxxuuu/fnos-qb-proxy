package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strings"
	"sync"
)

type FnosProxy struct {
	*httputil.ReverseProxy
	debug            bool
	expectedPassword string
	sidMu            sync.Mutex
	sid              string
	port             int
	qb               *Qbit
}

func NewFnosProxy(debug bool, expectedPassword string, port int) *FnosProxy {
	qb := NewQbit()
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if uds, err := qb.GetUds(); err == nil {
				return net.Dial("unix", uds)
			} else {
				return nil, fmt.Errorf("get unix socket path: %w", err)
			}
		},
	}
	p := &FnosProxy{
		debug:            debug,
		expectedPassword: expectedPassword,
		port:             port,
		qb:               qb,
	}

	p.ReverseProxy = &httputil.ReverseProxy{
		Transport:      transport,
		Rewrite:        p.Rewrite,
		ModifyResponse: p.ModifyResponse,
		ErrorHandler:   p.ErrorHandler,
	}
	return p
}

// fetch makes an HTTP request to qBittorrent via unix socket
func (p *FnosProxy) fetch(method string, path string, body io.Reader, configure func(*http.Request)) (*http.Response, error) {
	client := &http.Client{Transport: p.Transport}
	req, err := http.NewRequest(method, "http://unix"+path, body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Allow caller to configure the request
	if configure != nil {
		configure(req)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}

	return resp, nil
}

func (p *FnosProxy) debugf(format string, args ...any) {
	if p.debug {
		fmt.Printf(format, args...)
	}
}

func (p *FnosProxy) autoAuth() bool {
	return p.expectedPassword == ""
}

// reloadSid reuses the session the download center already authenticated.
// The upstream password is masked in the process arguments and qBittorrent bans
// clients that keep guessing it, so there is no password fallback at all.
// ensureSid makes sure a session cookie is available before a request is
// forwarded, so the very first API call is authenticated instead of being
// answered with 403 while the cookie is still being fetched.
func (p *FnosProxy) ensureSid() error {
	p.sidMu.Lock()
	defer p.sidMu.Unlock()
	if p.sid != "" {
		return nil
	}
	return p.reloadSid()
}

func (p *FnosProxy) reloadSid() error {
	if !p.autoAuth() {
		return nil
	}
	uds, err := p.qb.GetUds()
	if err != nil {
		return fmt.Errorf("get socket path: %w", err)
	}
	if sid := pickWorkingSession(uds, sessionsFromDownloadCenter()); sid != "" {
		p.sid = sid
		p.debugf("reused sid: %s\n", sid)
		return nil
	}
	return fmt.Errorf("no usable SID in the download center memory")
}

// ServeHTTP answers the WebUI login endpoint locally: the session cookie is
// always injected by the proxy, so the password never reaches qBittorrent.
func (p *FnosProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/api/v2/auth/login" {
		p.handleLogin(w, r)
		return
	}
	p.ReverseProxy.ServeHTTP(w, r)
}

func (p *FnosProxy) handleLogin(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if p.expectedPassword != "" && r.PostFormValue("password") != p.expectedPassword {
		p.debugf("login rejected\n")
		fmt.Fprint(w, "Fails.")
		return
	}
	fmt.Fprint(w, "Ok.")
}

func (p *FnosProxy) ErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	fmt.Printf("http: proxy error: %v\n", err)
	w.WriteHeader(http.StatusBadGateway)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, "<h1>Proxy Error</h1><p>%v</p>", err)
}

func (p *FnosProxy) Rewrite(r *httputil.ProxyRequest) {
	p.debugf("request: %v\n", r.In.URL.Path)
	r.Out.URL.Scheme = "http"
	r.Out.URL.Host = "unix"
	r.Out.Host = "localhost"
	r.Out.Header.Del("Referer")
	r.Out.Header.Del("Origin")
	if err := p.ensureSid(); err != nil {
		p.debugf("ensure sid: %v\n", err)
	}
	if p.sid != "" {
		r.Out.AddCookie(&http.Cookie{
			Name:  "SID",
			Value: p.sid,
		})
	}
}

func (p *FnosProxy) ModifyResponse(resp *http.Response) error {
	if !p.autoAuth() {
		return nil
	}
	contentType := resp.Header.Get("Content-Type")
	isHtml := strings.Contains(contentType, "text/html")

	// the session may have been rotated by qBittorrent: refresh it and replay
	// idempotent requests once with the new cookie
	if resp.StatusCode == http.StatusForbidden && !isHtml {
		if err := p.ensureSid(); err != nil {
			return err
		}
		if resp.Request.Method == http.MethodGet || resp.Request.Method == http.MethodHead {
			return p.refetch(resp)
		}
	}

	// Check if response is HTML with login form
	if resp.Request.URL.Path == "/" && isHtml {
		return p.handleHtmlIndex(resp)
	}
	return nil
}

// refetch replays the request with the current session cookie.
func (p *FnosProxy) refetch(resp *http.Response) error {
	newResp, err := p.fetch(resp.Request.Method, resp.Request.URL.Path, nil, func(req *http.Request) {
		req.Header = resp.Request.Header.Clone()
		req.AddCookie(&http.Cookie{Name: "SID", Value: p.sid})
	})
	if err != nil {
		return fmt.Errorf("refetch request: %w", err)
	}
	*resp = *newResp
	return nil
}

func (p *FnosProxy) handleHtmlIndex(resp *http.Response) error {
	body, err := readBody(resp)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}
	if !hasLoginForm(body) {
		restoreBody(resp, body)
		return nil
	}

	p.debugf("login page detected, refetching with new SID...\n")
	// update the sid
	if err := p.reloadSid(); err != nil {
		return fmt.Errorf("reload SID: %w", err)
	}

	// refetch the request with new sid
	newResp, err := p.fetch(resp.Request.Method, resp.Request.URL.Path, nil, func(req *http.Request) {
		req.AddCookie(&http.Cookie{
			Name:  "SID",
			Value: p.sid,
		})
	})
	if err != nil {
		return fmt.Errorf("refetch request: %w", err)
	}

	*resp = *newResp
	return nil
}

func readBody(resp *http.Response) ([]byte, error) {
	var reader io.ReadCloser
	var err error

	// Ensure original body is closed eventually
	defer resp.Body.Close()

	if resp.Header.Get("Content-Encoding") == "gzip" {
		reader, err = gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
	} else {
		reader = resp.Body
	}

	return io.ReadAll(reader)
}

func restoreBody(resp *http.Response, body []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.Header.Del("Content-Encoding")
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
}

func hasLoginForm(body []byte) bool {
	match, _ := regexp.MatchString(`<form[^>]+id=["']loginform["']`, string(body))
	return match
}
