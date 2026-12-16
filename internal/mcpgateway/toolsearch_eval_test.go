// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/a2atools"
	"github.com/stateracloud/koinon/internal/askuser"
	"github.com/stateracloud/koinon/internal/envtools"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/githubtools"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// evalDir holds the recall eval of search_tools (#1921): the tool lists of MCP servers (servers/<target>.json) and
// a fixed query set (queries.json).
const evalDir = "testdata/toolsearch-eval"

// recallFloor is the least recall@5 that the eval accepts. It is a guard against a change of the ranker that makes
// it worse, not the target: docs/dev/tool-search-eval.md has the measured numbers.
const recallFloor = 0.85

// evalServer is the tool list of one MCP server. Source and License say where the list comes from.
type evalServer struct {
	Source  string `json:"source"`
	License string `json:"license"`
	Tools   []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	} `json:"tools"`
}

// evalQuery is one query and the full name (<target>_<tool>) of the tool it should find. Kind is lexical when each
// word of the query that the index keeps is also a word of the wanted tool's name or description, and paraphrase
// when one is not: a lexical query is the easy case for a word ranker.
type evalQuery struct {
	Query string `json:"query"`
	Want  string `json:"want"`
	Kind  string `json:"kind"`
}

const (
	kindLexical    = "lexical"
	kindParaphrase = "paraphrase"
)

// absent gives the words of query that are not words of text, in the order of the query.
func absent(query, text string) []string {
	have := map[string]bool{}
	for _, w := range mcpgateway.Words(text) {
		have[w] = true
	}
	var out []string
	for _, w := range mcpgateway.Words(query) {
		if !have[w] && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// evalResult is the outcome of the eval: recall at 1 and at 5, the mean reciprocal rank (in the first 20), recall@5
// for each target and each kind of query, and the queries whose tool was not in the first 5.
type evalResult struct {
	tools, queries   int
	recall1, recall5 float64
	mrr              float64
	misses           []string
	perTarget        map[string][2]int // found in the first 5, queries
	perKind          map[string][2]int // found in the first 5, queries
}

// builtinTools are the tools of the MCP servers that Koinon ships, read from their code, under the target names an
// agent sees: the code-host tools ("github"), the Koinon tools ("koinon"), the environment tools ("environment")
// and the remote agent tools (an org's A2A target, here "acme-agents").
func builtinTools(ctx context.Context) []*mcp.Tool {
	GinkgoHelper()
	listed := func(h interface{ Handler() http.Handler }) []*mcp.Tool {
		srv := httptest.NewServer(h.Handler())
		defer srv.Close()
		c := mcp.NewClient(&mcp.Implementation{Name: "eval", Version: "0"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = s.Close() }()
		res, err := s.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		return res.Tools
	}
	gh, err := githubtools.New(nil, githubtools.Options{})
	Expect(err).NotTo(HaveOccurred())
	byTarget := map[string][]*mcp.Tool{
		"github":                  listed(gh),
		gateway.KoinonTarget:      listed(askuser.New(nil, askuser.Options{})),
		gateway.EnvironmentTarget: envtools.New(nil).Tools(),
		"acme-agents":             a2atools.New(a2atools.Options{}).Tools(),
	}
	var out []*mcp.Tool
	for target, tools := range byTarget {
		Expect(tools).NotTo(BeEmpty(), target)
		for _, t := range tools {
			c := *t
			c.Name = target + "_" + t.Name
			out = append(out, &c)
		}
	}
	return out
}

// loadEval reads the tool lists and the queries. The tool names get the target prefix, as tools/list gives them.
func loadEval(ctx context.Context) ([]*mcp.Tool, []evalQuery) {
	GinkgoHelper()
	files, err := filepath.Glob(filepath.Join(evalDir, "servers", "*.json"))
	Expect(err).NotTo(HaveOccurred())
	Expect(files).NotTo(BeEmpty())
	tools := builtinTools(ctx)
	byName := map[string]*mcp.Tool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		Expect(err).NotTo(HaveOccurred())
		var s evalServer
		Expect(json.Unmarshal(b, &s)).To(Succeed(), f)
		Expect(s.Source).NotTo(BeEmpty(), "%s names its source", f)
		Expect(s.License).NotTo(BeEmpty(), "%s names its licence", f)
		target := strings.TrimSuffix(filepath.Base(f), ".json")
		for _, t := range s.Tools {
			name := target + "_" + t.Name
			Expect(byName).NotTo(HaveKey(name), "the tool %s is listed twice", name)
			var schema any = map[string]any{"type": "object"}
			if len(t.InputSchema) > 0 {
				Expect(json.Unmarshal(t.InputSchema, &schema)).To(Succeed(), name)
			}
			tool := &mcp.Tool{Name: name, Description: t.Description, InputSchema: schema}
			tools = append(tools, tool)
			byName[name] = tool
		}
	}
	b, err := os.ReadFile(filepath.Join(evalDir, "queries.json"))
	Expect(err).NotTo(HaveOccurred())
	var qs []evalQuery
	Expect(json.Unmarshal(b, &qs)).To(Succeed())
	Expect(qs).NotTo(BeEmpty())
	for _, q := range qs {
		want, ok := byName[q.Want]
		Expect(ok).To(BeTrue(), "the query %q wants %s, which no server lists", q.Query, q.Want)
		kind := kindLexical
		if len(absent(q.Query, want.Name+" "+want.Description)) > 0 {
			kind = kindParaphrase
		}
		Expect(q.Kind).To(Equal(kind), "the kind of the query %q", q.Query)
	}
	return tools, qs
}

func runEval(tools []*mcp.Tool, qs []evalQuery) evalResult {
	r := evalResult{tools: len(tools), queries: len(qs), perTarget: map[string][2]int{}, perKind: map[string][2]int{}}
	byName := map[string]*mcp.Tool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	var hit1, hit5 int
	for _, q := range qs {
		got := mcpgateway.SearchIndex(tools, q.Query, 20)
		rank := slices.Index(got, q.Want) + 1    // 0: not in the first 20
		target, _, _ := strings.Cut(q.Want, "_") // a target name has no "_"
		pt, pk := r.perTarget[target], r.perKind[q.Kind]
		pt[1]++
		pk[1]++
		if rank == 1 {
			hit1++
		}
		if rank >= 1 && rank <= 5 {
			hit5++
			pt[0]++
			pk[0]++
		} else {
			want := byName[q.Want]
			top := got[:min(3, len(got))]
			r.misses = append(r.misses, fmt.Sprintf("%-50q want %-40s rank %-2d lacks %v top %v", q.Query, q.Want, rank, absent(q.Query, want.Name+" "+want.Description), top))
		}
		r.perTarget[target], r.perKind[q.Kind] = pt, pk
		if rank > 0 {
			r.mrr += 1 / float64(rank)
		}
	}
	n := float64(len(qs))
	r.recall1, r.recall5, r.mrr = float64(hit1)/n, float64(hit5)/n, r.mrr/n
	return r
}

func (r evalResult) report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "search_tools recall eval: %d tools, %d queries\n", r.tools, r.queries)
	fmt.Fprintf(&b, "recall@1 %.3f  recall@5 %.3f  MRR@20 %.3f\n", r.recall1, r.recall5, r.mrr)
	for _, k := range []string{kindLexical, kindParaphrase} {
		pk := r.perKind[k]
		fmt.Fprintf(&b, "  %-12s recall@5 %.3f (%d/%d)\n", k, float64(pk[0])/float64(max(pk[1], 1)), pk[0], pk[1])
	}
	targets := make([]string, 0, len(r.perTarget))
	for t := range r.perTarget {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	for _, t := range targets {
		pt := r.perTarget[t]
		fmt.Fprintf(&b, "  %-12s recall@5 %.3f (%d/%d)\n", t, float64(pt[0])/float64(pt[1]), pt[0], pt[1])
	}
	if len(r.misses) > 0 {
		fmt.Fprintf(&b, "not in the first 5:\n")
		for _, m := range r.misses {
			fmt.Fprintf(&b, "  %s\n", m)
		}
	}
	return b.String()
}

// issue #1921: the recall of search_tools over the tool lists of real MCP servers, with a fixed query set. The
// make target eval-tool-search runs it and prints the numbers.
var _ = Describe("the recall of search_tools", func() {
	It("finds the wanted tool in the first 5 for at least the floor of the queries", func(ctx SpecContext) {
		tools, qs := loadEval(ctx)
		r := runEval(tools, qs)
		GinkgoWriter.Print(r.report())
		if os.Getenv("KOINON_TOOL_SEARCH_EVAL") != "" {
			// The make target: the numbers go to the terminal whatever the verbosity.
			_, _ = fmt.Fprint(os.Stdout, "\n"+r.report())
		}
		Expect(r.recall5).To(BeNumerically(">=", recallFloor))
	})
})
