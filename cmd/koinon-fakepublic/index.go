// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

const (
	// jsonType is the PEP 691 JSON form of a simple index page.
	jsonType = "application/vnd.pypi.simple.v1+json"
	// uploadTime is the upload time of the wheel (PEP 700): long before any minimum age that a client sets,
	// so pip with PIP_UPLOADED_PRIOR_TO and uv with UV_EXCLUDE_NEWER accept the file.
	uploadTime = "2020-01-01T00:00:00.000000Z"
)

// registerIndex serves the simple index of one project and its wheel. host is the public host name that the
// project page links to. Each page comes as PEP 503 HTML or as the PEP 691 JSON form, by the Accept header.
func registerIndex(mux *http.ServeMux, host string, wheel []byte) {
	sum := sha256.Sum256(wheel)
	digest := hex.EncodeToString(sum[:])
	mux.HandleFunc("GET /simple/{$}", func(w http.ResponseWriter, r *http.Request) {
		if wantsJSON(r.Header.Get("Accept")) {
			writeJSON(w, map[string]any{"meta": map[string]string{"api-version": "1.1"}, "projects": []map[string]string{{"name": project}}})
			return
		}
		w.Header().Set("Vary", "Accept")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html><body><a href=\"/simple/%s/\">%s</a></body></html>\n", project, project)
	})
	projectPage := func(w http.ResponseWriter, r *http.Request) {
		link := "https://" + host + "/files/" + wheelName
		if wantsJSON(r.Header.Get("Accept")) {
			writeJSON(w, map[string]any{
				"meta": map[string]string{"api-version": "1.1"},
				"name": project,
				"files": []map[string]any{{
					"filename": wheelName, "url": link, "hashes": map[string]string{"sha256": digest},
					"upload-time": uploadTime, "size": len(wheel),
				}},
				"versions": []string{version},
			})
			return
		}
		w.Header().Set("Vary", "Accept")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html><body><a href=\"%s\">%s</a></body></html>\n", html.EscapeString(link+"#sha256="+digest), wheelName)
	}
	mux.HandleFunc("GET /simple/"+project+"/{$}", projectPage)
	mux.HandleFunc("GET /simple/"+project, projectPage)
	mux.HandleFunc("GET /files/"+wheelName, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(wheel)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Content-Type", jsonType)
	_ = json.NewEncoder(w).Encode(v)
}

// wantsJSON reports whether the Accept header ranks the PEP 691 JSON form above every HTML form. A client that
// names no type (the e2e story's own Python code) gets HTML.
func wantsJSON(accept string) bool {
	var jsonQ, htmlQ float64
	for _, part := range strings.Split(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		q := 1.0
		if s, ok := params["q"]; ok {
			if v, err := strconv.ParseFloat(s, 64); err == nil {
				q = v
			}
		}
		switch mt {
		case jsonType:
			jsonQ = max(jsonQ, q)
		case "application/vnd.pypi.simple.v1+html", "text/html", "*/*":
			htmlQ = max(htmlQ, q)
		}
	}
	return jsonQ > 0 && jsonQ >= htmlQ
}
