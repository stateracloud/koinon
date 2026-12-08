// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrRefused is the answer of GHCR to a delete of a public version with more than 5000 downloads.
// The tool logs it and goes on.
var ErrRefused = errors.New("GHCR refuses to delete a public version with more than 5000 downloads")

// GitHub reads and deletes container package versions through the GitHub REST packages API.
type GitHub struct {
	API    string // https://api.github.com
	Token  string
	Owner  string // the org or user that owns the packages
	User   bool   // the owner is a user, not an org
	Client *http.Client
}

// Package is one container package of the owner.
type Package struct {
	Name string // the full package name: koinon/api
	Repo string // the repository it is linked to: owner/name, or "" when it is not linked
}

func (g *GitHub) base() string {
	kind := "orgs"
	if g.User {
		kind = "users"
	}
	return strings.TrimSuffix(g.API, "/") + "/" + kind + "/" + url.PathEscape(g.Owner) + "/packages"
}

// Packages lists every container package of the owner.
func (g *GitHub) Packages(ctx context.Context) ([]Package, error) {
	var out []Package
	err := g.pages(ctx, g.base()+"?package_type=container", func(body []byte) (int, error) {
		var page []struct {
			Name       string `json:"name"`
			Repository *struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		for _, p := range page {
			pkg := Package{Name: p.Name}
			if p.Repository != nil {
				pkg.Repo = p.Repository.FullName
			}
			out = append(out, pkg)
		}
		return len(page), nil
	})
	return out, err
}

// Versions lists every version of one container package. Package in the result is the full
// package name; the caller shortens it.
func (g *GitHub) Versions(ctx context.Context, pkg string) ([]Version, error) {
	var out []Version
	u := g.base() + "/container/" + url.PathEscape(pkg) + "/versions?state=active"
	err := g.pages(ctx, u, func(body []byte) (int, error) {
		var page []struct {
			ID       int64     `json:"id"`
			Name     string    `json:"name"`
			Created  time.Time `json:"created_at"`
			Metadata struct {
				Container struct {
					Tags []string `json:"tags"`
				} `json:"container"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		for _, v := range page {
			out = append(out, Version{Package: pkg, ID: v.ID, Digest: v.Name, Tags: v.Metadata.Container.Tags, Created: v.Created})
		}
		return len(page), nil
	})
	return out, err
}

// Delete deletes one package version. It returns ErrRefused when GHCR refuses because of the
// download count.
func (g *GitHub) Delete(ctx context.Context, pkg string, id int64) error {
	u := fmt.Sprintf("%s/container/%s/versions/%d", g.base(), url.PathEscape(pkg), id)
	body, status, err := g.do(ctx, http.MethodDelete, u)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusNoContent || status == http.StatusOK:
		return nil
	case refusal(status, body):
		return fmt.Errorf("%w: %s", ErrRefused, strings.TrimSpace(string(body)))
	default:
		return fmt.Errorf("DELETE %s: HTTP %d: %s", u, status, strings.TrimSpace(string(body)))
	}
}

// refusal reports whether a delete answer is the download-count refusal. GitHub answers with a
// 4xx and a message that names the 5000 downloads.
func refusal(status int, body []byte) bool {
	if status < 400 || status >= 500 {
		return false
	}
	var msg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &msg)
	m := strings.ToLower(msg.Message)
	return strings.Contains(m, "5000") && strings.Contains(m, "download")
}

const perPage = 100

// pages reads a list endpoint page by page until a page is short.
func (g *GitHub) pages(ctx context.Context, u string, each func([]byte) (int, error)) error {
	for page := 1; ; page++ {
		pu := fmt.Sprintf("%s&per_page=%d&page=%d", u, perPage, page)
		body, status, err := g.do(ctx, http.MethodGet, pu)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET %s: HTTP %d: %s", pu, status, strings.TrimSpace(string(body)))
		}
		n, err := each(body)
		if err != nil {
			return fmt.Errorf("GET %s: %w", pu, err)
		}
		if n < perPage {
			return nil
		}
	}
}

func (g *GitHub) do(ctx context.Context, method, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := g.Client.Do(req) // #nosec G704 -- the API base is a flag; the default is api.github.com
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return body, resp.StatusCode, err
}
