// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

var defaultTransport = &http.Transport{
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 100,
	IdleConnTimeout:     90 * time.Second,
	DialContext: (&net.Dialer{
		KeepAlive: 30 * time.Second,
	}).DialContext,
}

// EphemeralTransport is for proxying to short-lived upstreams (sandbox daemons)
// where connection reuse is unsafe because the upstream can disappear at any time.
var EphemeralTransport = &http.Transport{
	DisableKeepAlives: true,
	DialContext: (&net.Dialer{
		KeepAlive: 30 * time.Second,
	}).DialContext,
}

type ProxyOption func(*proxyConfig)

type proxyConfig struct {
	transport http.RoundTripper
	label     string
}

func WithTransport(t http.RoundTripper) ProxyOption {
	return func(c *proxyConfig) { c.transport = t }
}

func WithLabel(label string) ProxyOption {
	return func(c *proxyConfig) { c.label = label }
}

type countingResponseWriter struct {
	gin.ResponseWriter
	bytesWritten atomic.Int64
}

func (w *countingResponseWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.bytesWritten.Add(int64(n))
	return n, err
}

// ProxyRequest handles proxying requests to a sandbox's container
//
//	@Tags			toolbox
//	@Summary		Proxy requests to the sandbox toolbox
//	@Description	Forwards the request to the specified sandbox's container
//	@Param			workspaceId	path		string	true	"Sandbox ID"
//	@Param			projectId	path		string	true	"Project ID"
//	@Param			path		path		string	true	"Path to forward"
//	@Success		200			{object}	string	"Proxied response"
//	@Failure		400			{object}	string	"Bad request"
//	@Failure		401			{object}	string	"Unauthorized"
//	@Failure		404			{object}	string	"Sandbox container not found"
//	@Failure		409			{object}	string	"Sandbox container conflict"
//	@Failure		500			{object}	string	"Internal server error"
//	@Router			/workspaces/{workspaceId}/{projectId}/toolbox/{path} [get]
func NewProxyRequestHandler(getProxyTarget func(*gin.Context) (targetUrl *url.URL, extraHeaders map[string]string, err error), modifyResponse func(*http.Response) error, opts ...ProxyOption) gin.HandlerFunc {
	cfg := proxyConfig{transport: defaultTransport}
	for _, o := range opts {
		o(&cfg)
	}

	return func(ctx *gin.Context) {
		target, extraHeaders, err := getProxyTarget(ctx)
		if err != nil {
			// Error already sent to the context
			return
		}

		if target == nil {
			return
		}

		reverseProxy := &httputil.ReverseProxy{
			Director: func(req *http.Request) {
				req.Host = target.Host
				req.URL.Scheme = target.Scheme
				req.URL.Host = target.Host
				req.URL.Path = target.Path
				req.URL.RawPath = target.RawPath
				if target.RawQuery == "" || req.URL.RawQuery == "" {
					req.URL.RawQuery = target.RawQuery + req.URL.RawQuery
				} else {
					req.URL.RawQuery = target.RawQuery + "&" + req.URL.RawQuery
				}
				for key, value := range extraHeaders {
					req.Header.Add(key, value)
				}
			},
			Transport:      cfg.transport,
			ModifyResponse: modifyResponse,
		}

		isMultipart := false
		var crw *countingResponseWriter

		origModify := reverseProxy.ModifyResponse
		reverseProxy.ModifyResponse = func(res *http.Response) error {
			ct := res.Header.Get("Content-Type")
			if strings.Contains(strings.ToLower(ct), "multipart/") {
				isMultipart = true
			}
			if origModify != nil {
				return origModify(res)
			}
			return nil
		}

		reverseProxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
			label := cfg.label
			if label == "" {
				label = "proxy"
			}
			slog.Error("[MULTIPART-DEBUG] "+label+": proxy error",
				"path", req.URL.Path, "error", err)
			rw.WriteHeader(http.StatusBadGateway)
		}

		crw = &countingResponseWriter{ResponseWriter: ctx.Writer}
		ctx.Writer = crw
		reverseProxy.ServeHTTP(crw, ctx.Request)

		if isMultipart {
			label := cfg.label
			if label == "" {
				label = "proxy"
			}
			slog.Info("[MULTIPART-DEBUG] "+label+": response relayed",
				"path", ctx.Request.URL.Path,
				"status", crw.Status(),
				"bytesWritten", crw.bytesWritten.Load())
		}
	}
}
