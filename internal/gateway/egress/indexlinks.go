// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Links of a package index (ADR 0129 decision 7, issue #616).
//
// A PyPI simple index (PEP 503 HTML, PEP 691 JSON) links to absolute https://files.pythonhosted.org/...
// URLs. pip and uv follow those links as they are, so with PIP_INDEX_URL at <egress>/egress/pypi.org/simple
// the download would leave the gateway and the sandbox's L4 policy would refuse it. The gateway does what an
// artifact proxy does (devpi without mirror_use_external_urls, Artifactory and Nexus remote repositories):
// it rewrites each absolute https link of an index page into the gateway form /egress/<host>/<path>, which
// the client resolves against the index URL. The next request comes through the gateway again, so the route
// table, the logs and the refusal vocabulary decide it like any other request: L7 inspection stays on every
// route, and no CONNECT tunnel is opened (ADR 0120). A host without a route gets no_route there.
//
// Only an index page is rewritten: a GET of a path under /simple/ whose response is HTML or the PEP 691 JSON
// type. A package file, a web page fetched through "*" and every other body pass unchanged.

// maxIndexBody bounds the index page the gateway rewrites in memory. The largest simple pages of PyPI are a few
// MiB. A larger page passes unchanged and is logged: its links then fail at no_route, never in silence.
const maxIndexBody = 32 << 20

// indexTypes are the media types of a simple index page.
var indexTypes = []string{"text/html", "application/vnd.pypi.simple.v1+html", "application/vnd.pypi.simple.v1+json"}

// absoluteLink is an absolute https URL up to the first "/" of its path: the authority is group 1.
var absoluteLink = regexp.MustCompile(`https://([A-Za-z0-9.-]+(?::[0-9]{1,5})?)/`)

// isIndexPath reports whether path (escaped) is a page of a simple index.
func isIndexPath(method, path string) bool {
	return (method == http.MethodGet || method == http.MethodHead) && (path == "/simple" || strings.HasPrefix(path, "/simple/"))
}

// isIndexType reports whether the Content-Type is one of indexTypes.
func isIndexType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	for _, t := range indexTypes {
		if mt == t {
			return true
		}
	}
	return false
}

// rewriteIndexLinks rewrites the absolute https links of an index response to the gateway form. It reports
// false when it left the body as it was (not an index page, an encoded body, or a page over the cap).
func rewriteIndexLinks(resp *http.Response) (bool, error) {
	if resp.Request == nil || resp.StatusCode != http.StatusOK || !isIndexType(resp.Header.Get("Content-Type")) {
		return false, nil
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		return false, nil
	}
	if resp.Body == nil || resp.Body == http.NoBody {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBody+1))
	if err != nil {
		_ = resp.Body.Close()
		return false, err
	}
	if len(body) > maxIndexBody {
		// Too large to rewrite: pass it through whole.
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		return false, nil
	}
	_ = resp.Body.Close()
	out := absoluteLink.ReplaceAllFunc(body, func(m []byte) []byte {
		host, port := hostPort(strings.ToLower(string(absoluteLink.FindSubmatch(m)[1])))
		return []byte(PathPrefix + canonicalAuthority(host, port) + "/")
	})
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return true, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}
