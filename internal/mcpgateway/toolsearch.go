// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// SearchToolsName is the name of the tool that finds tools on a progressive surface (ADR 0132, amendment of
// 2026-12-14 for #1918, decision 3).
const SearchToolsName = "search_tools"

const (
	// searchQueryMax is the most characters of a query.
	searchQueryMax = 500
	// searchLimitDefault, searchLimitMin and searchLimitMax bound the matches of one search.
	searchLimitDefault = 5
	searchLimitMin     = 1
	searchLimitMax     = 20

	// bm25K1 and bm25B are the usual BM25 constants (Robertson and Zaragoza; Lucene's defaults).
	bm25K1 = 1.2
	bm25B  = 0.75
	// schemaDepth is how deep the index reads nested arguments of an input schema.
	schemaDepth = 3
)

// stopWords are words that say nothing about a tool. A query of these only matches no tool.
var stopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true, "be": true, "by": true, "for": true,
	"from": true, "how": true, "i": true, "in": true, "into": true, "is": true, "it": true, "its": true, "me": true,
	"my": true, "of": true, "on": true, "or": true, "that": true, "the": true, "this": true, "to": true,
	"what": true, "which": true, "with": true,
}

// toolIndex is a BM25 index of tools. It indexes the name of each tool, its description, and the name and
// description of each argument. It holds the tools it was built from and nothing else: the caller decides which
// tools an agent may find.
type toolIndex struct {
	docs   []indexedTool
	df     map[string]int // the number of tools that have the word
	avgLen float64
}

type indexedTool struct {
	tool *mcp.Tool
	tf   map[string]int
	len  int
}

func newToolIndex(tools []*mcp.Tool) *toolIndex {
	ix := &toolIndex{df: map[string]int{}}
	total := 0
	for _, t := range tools {
		if t == nil {
			continue
		}
		d := indexedTool{tool: t, tf: map[string]int{}}
		add := func(text string) {
			for _, w := range words(text) {
				d.tf[w]++
				d.len++
			}
		}
		add(t.Name)
		add(t.Description)
		for _, a := range schemaArgs(t.InputSchema) {
			add(a)
		}
		for w := range d.tf {
			ix.df[w]++
		}
		total += d.len
		ix.docs = append(ix.docs, d)
	}
	if len(ix.docs) > 0 {
		ix.avgLen = float64(total) / float64(len(ix.docs))
	}
	return ix
}

// search gives at most limit tools that match a word of query, best first. Tools with the same score are in
// the order of their names, so one query always gives one order.
func (ix *toolIndex) search(query string, limit int) []*mcp.Tool {
	q := words(query)
	slices.Sort(q)
	q = slices.Compact(q)
	type hit struct {
		tool  *mcp.Tool
		score float64
	}
	var hits []hit
	n := float64(len(ix.docs))
	for _, d := range ix.docs {
		score := 0.0
		for _, w := range q {
			tf := float64(d.tf[w])
			if tf == 0 {
				continue
			}
			df := float64(ix.df[w])
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			// A tool with a term frequency has words, so avgLen is above 0 here. The guard keeps a score a number
			// if that ever changes: a length norm of 1 is the norm of a tool of the average length.
			norm := 1.0
			if ix.avgLen > 0 {
				norm = 1 - bm25B + bm25B*float64(d.len)/ix.avgLen
			}
			score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*norm)
		}
		if score > 0 {
			hits = append(hits, hit{d.tool, score})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return strings.Compare(a.tool.Name, b.tool.Name)
	})
	out := make([]*mcp.Tool, 0, min(limit, len(hits)))
	for _, h := range hits[:min(limit, len(hits))] {
		out = append(out, h.tool)
	}
	return out
}

// words splits text into lower-case words. A word ends at a character that is not a letter or a digit, at a
// change from a lower-case letter or a digit to an upper-case letter (dueDate is due and date), and before the last
// capital of a run of two or more capitals that a lower-case letter follows (HTTPGet is http and get, IDToken is id
// and token). A single capital before a capitalised word stays with it (OAuthToken is oauth and token). A plural
// folds to its singular (issues is issue, entries is entry). Stop words are left out.
func words(text string) []string {
	var (
		out []string
		cur []rune
		run int // the capitals at the end of cur
	)
	flush := func() {
		if len(cur) > 0 {
			if w := fold(string(cur)); !stopWords[w] {
				out = append(out, w)
			}
			cur = cur[:0]
		}
		run = 0
	}
	rs := []rune(text)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) {
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			switch {
			case len(cur) > 0 && run == 0:
				// A lower-case letter or a digit before a capital: a new word.
				flush()
			case run >= 2 && nextLower:
				// The last capital of a run starts the next word: HTTP|Get.
				flush()
			}
			cur = append(cur, unicode.ToLower(r))
			run++
			continue
		}
		cur = append(cur, unicode.ToLower(r))
		run = 0
	}
	flush()
	return out
}

// fold makes a plural its singular, for the plain English plurals only.
func fold(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us"):
		return w[:len(w)-1]
	}
	return w
}

// schemaArgs gives the name and the description of each argument of an input schema, nested arguments to
// schemaDepth included. The SDK gives a schema as a map, raw JSON or a schema type, so it is read as JSON. A part
// of the schema that is not an object (a boolean schema, a description that is not text) gives only what it can:
// the other arguments are still indexed.
func schemaArgs(schema any) []string {
	if schema == nil {
		return nil
	}
	b, ok := schema.(json.RawMessage)
	if !ok {
		var err error
		if b, err = json.Marshal(schema); err != nil {
			return nil
		}
	}
	var root any
	if json.Unmarshal(b, &root) != nil {
		return nil
	}
	var out []string
	var walk func(s any, depth int)
	walk = func(s any, depth int) {
		m, ok := s.(map[string]any)
		if !ok || depth > schemaDepth {
			return
		}
		if props, ok := m["properties"].(map[string]any); ok {
			names := make([]string, 0, len(props))
			for n := range props {
				names = append(names, n)
			}
			slices.Sort(names)
			for _, n := range names {
				out = append(out, n)
				if p, ok := props[n].(map[string]any); ok {
					if d, ok := p["description"].(string); ok {
						out = append(out, d)
					}
				}
				walk(props[n], depth+1)
			}
		}
		switch items := m["items"].(type) {
		case map[string]any:
			walk(items, depth+1)
		case []any:
			for _, it := range items {
				if im, ok := it.(map[string]any); ok {
					if d, ok := im["description"].(string); ok {
						out = append(out, d)
					}
				}
				walk(it, depth+1)
			}
		}
	}
	walk(root, 1)
	return out
}

// searchArgs are the arguments of search_tools.
type searchArgs struct {
	Query *string  `json:"query"`
	Limit *float64 `json:"limit"`
}

// searchMatch is one tool that search_tools gives: what the agent needs to call it with no other step.
type searchMatch struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputSchema any    `json:"inputSchema"`
}

type searchResult struct {
	Tools []searchMatch `json:"tools"`
}

// searchTools is the search_tools tool: it finds the tools that agent may call that match a query, best first
// (ADR 0132, amendment of 2026-12-14 for #1918, decision 3). It gives the result and the number of matches.
//
// The index holds the tools that tools/list gives the agent, with the same checks: granted, own org, vetted
// against the pinned list, not left out. It is built from the lists at each search, so a changed grant or list
// is in the next search. The query goes to no target, and no log line or refusal quotes it.
func (g *Gateway) searchTools(ctx context.Context, agent gateway.AgentRef, args json.RawMessage) (*mcp.CallToolResult, int) {
	query, limit, refusal := parseSearchArgs(args)
	if refusal != "" {
		return refusedResult(refusal), 0
	}
	tools := g.o.Scrub.ToolList(agent.Org, g.listTools(scrubCtx(ctx, agent), agent)).Tools
	found := newToolIndex(tools).search(query, limit)
	res := searchResult{Tools: make([]searchMatch, 0, len(found))}
	for _, t := range found {
		res.Tools = append(res.Tools, searchMatch{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	b, err := json.Marshal(res)
	if err != nil {
		return refusedResult("refused: a tool's schema cannot be written as JSON"), 0
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: res}, len(res.Tools)
}

// parseSearchArgs reads the arguments of search_tools. A refusal names the argument, never its value.
func parseSearchArgs(raw json.RawMessage) (query string, limit int, refusal string) {
	var a searchArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(bytes.TrimSpace(raw)) > 0 {
		// One object and nothing after it: a second object or other text is not part of the arguments.
		if err := dec.Decode(&a); err != nil {
			return "", 0, "refused: the arguments must be an object with query and an optional limit"
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return "", 0, "refused: the arguments must be an object with query and an optional limit"
		}
	}
	if a.Query == nil || strings.TrimSpace(*a.Query) == "" {
		return "", 0, "refused: the query must be text"
	}
	if utf8.RuneCountInString(*a.Query) > searchQueryMax {
		return "", 0, "refused: the query must be at most 500 characters"
	}
	limit = searchLimitDefault
	if a.Limit != nil {
		l := *a.Limit
		if l != math.Trunc(l) || l < searchLimitMin || l > searchLimitMax {
			return "", 0, "refused: the limit must be a whole number from 1 to 20"
		}
		limit = int(l)
	}
	return *a.Query, limit, ""
}
