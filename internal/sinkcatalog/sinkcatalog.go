// SPDX-License-Identifier: Apache-2.0

// Package sinkcatalog is Koinon's reviewed list of MCP server tools and their leak guard
// declarations (ADR 0092 amendment 2026-12-14, #1065). It is built into the binary and is versioned
// with each release, as the default price list is (pricing/default.yaml).
//
// The rules:
//
//   - An entry names one server, by a catalog id. It holds the tools that a person reviewed: per tool,
//     the reviewed pin hashes (mcptoolpin, the tool_hash the gateway pins, #1132), a full ADR 0091
//     declaration and a suggested tier.
//   - A tool matches an entry only when the entry names it and its current pin hash is one of the
//     reviewed hashes. A tool that does not match keeps the default declaration and the ask tier.
//   - An entry may require server config, such as an exact URL. A server that does not have it
//     cannot be linked to the entry.
//   - The catalog never reads what a server says about itself: the hints of a tool (readOnlyHint
//     and the others) are part of the hash, never an input to the class.
//   - An entry sets the auto tier only on a tool that sends at most a small payload in an address
//     or query, which the guard bounds: a fixed class none, internal or external-low, or the fetch
//     derivation.
//
// The recorded tool lists the hashes come from are in toollists/. hack/cmd/sinkcatalog computes the
// hashes from them and checks the catalog against them.
package sinkcatalog

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/stateracloud/koinon/internal/sinkclass"
)

//go:embed catalog.yaml
var catalogYAML []byte

// ToolLists holds the recorded tools/list results, as toollists/<file>. A release of an entry names
// its file.
//
//go:embed toollists/*.json
var ToolLists embed.FS

// Tiers an entry may suggest. "never" is an admin's decision only.
const (
	TierAsk  = "ask"
	TierAuto = "auto"
)

// Catalog is the reviewed list.
type Catalog struct {
	// Version identifies the catalog; it changes whenever an entry does.
	Version string   `yaml:"version"`
	Servers []Server `yaml:"servers"`
}

// Server is one catalog entry.
type Server struct {
	// ID is the catalog id an admin links a server to.
	ID    string `yaml:"id"`
	Title string `yaml:"title"`
	// Source is where the server's code is published.
	Source   string    `yaml:"source"`
	Releases []Release `yaml:"releases"`
	Requires Requires  `yaml:"requires"`
	// Upstream says where new releases are published and how to start one, for the scheduled check of
	// hack/cmd/sinkcatalog (#1929).
	Upstream Upstream `yaml:"upstream"`
	Tools    []Tool   `yaml:"tools"`
}

// Registries an upstream release is published to.
const (
	RegistryNPM  = "npm"
	RegistryPyPI = "pypi"
)

// Upstream is the package of an entry's server and the command that starts it over stdio.
type Upstream struct {
	// Registry is npm or pypi.
	Registry string `yaml:"registry"`
	// Package is the package name in the registry.
	Package string `yaml:"package"`
	// Command is the executable the package provides (npm bin, Python console script).
	Command string `yaml:"command"`
	// Env is what the server needs to start and list its tools. Never a secret: the values are in the
	// repository. A URL points nowhere real (127.0.0.1:9, the discard port).
	Env map[string]string `yaml:"env"`
}

// Release is one reviewed release of a server and the file of its recorded tool list.
type Release struct {
	Version  string `yaml:"version"`
	ToolList string `yaml:"toolList"`
}

// Requires is the server config an entry needs. Empty means none.
type Requires struct {
	// URLs, when set, are the only server URLs the entry applies to (exact match).
	URLs []string `yaml:"urls"`
}

// Tool is one reviewed tool of an entry.
type Tool struct {
	Name string `yaml:"name"`
	// Hashes are the reviewed pin hashes (hex SHA-256, mcptoolpin.Tool.Hash).
	Hashes      []string              `yaml:"hashes"`
	Declaration sinkclass.Declaration `yaml:"-"`
	Decl        declaration           `yaml:"declaration"`
	// Tier is the suggested tier: ask or auto.
	Tier string `yaml:"tier"`
}

// declaration is sinkclass.Declaration in the catalog's YAML.
type declaration struct {
	SinkClass            string   `yaml:"sinkClass"`
	Derivation           string   `yaml:"derivation"`
	AddressArgs          []string `yaml:"addressArgs"`
	ResultUntrustedInput *bool    `yaml:"resultUntrustedInput"`
	ResultPrivateData    *bool    `yaml:"resultPrivateData"`
}

// validate checks an upstream recipe: a known registry, and names that are safe on a command line.
func (u Upstream) validate() error {
	switch u.Registry {
	case RegistryNPM:
		if !npmPackageRE.MatchString(u.Package) {
			return fmt.Errorf("package %q is not an npm package name", u.Package)
		}
	case RegistryPyPI:
		if !pypiPackageRE.MatchString(u.Package) {
			return fmt.Errorf("package %q is not a PyPI project name", u.Package)
		}
	default:
		return fmt.Errorf("registry %q must be %s or %s", u.Registry, RegistryNPM, RegistryPyPI)
	}
	if !commandRE.MatchString(u.Command) {
		return fmt.Errorf("command %q is not a command name", u.Command)
	}
	for k, v := range u.Env {
		if !envNameRE.MatchString(k) || strings.ContainsAny(v, "\x00\n") {
			return fmt.Errorf("env %q: a name of upper-case letters, digits and _, and a one-line value", k)
		}
		for _, p := range runnerEnvPrefixes {
			if strings.HasPrefix(k, p) {
				return fmt.Errorf("env %q: the recorder sets %s itself, or it changes how the runner starts code", k, p)
			}
		}
	}
	return nil
}

// runnerEnvPrefixes are the starts of the names an entry may not set: a name that starts with one of them is
// refused, with or without a _ after it (PYTHONPATH, NODE_PATH, LD_PRELOAD). Such names change what the runner
// loads or where it writes, and the recorder sets PATH and HOME itself.
var runnerEnvPrefixes = []string{"PATH", "HOME", "LD", "DYLD", "NODE", "NPM", "PYTHON", "UV", "PIP", "XDG", "GH", "GITHUB", "ACTIONS", "RUNNER"}

var (
	npmPackageRE  = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]{0,100}/)?[a-z0-9][a-z0-9._-]{0,213}$`)
	pypiPackageRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,198}[A-Za-z0-9])?$`)
	commandRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
	envNameRE     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	versionRE     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}\.[0-9]{1,3}$`)
	idRE          = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	hashRE        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fileRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.json$`)
	toolRE        = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
)

// Parse reads and validates a catalog.
func Parse(b []byte) (Catalog, error) {
	var c Catalog
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return Catalog{}, fmt.Errorf("sinkcatalog: %w", err)
	}
	if !versionRE.MatchString(c.Version) {
		return Catalog{}, fmt.Errorf("sinkcatalog: version %q must look like 2026-12-14.1", c.Version)
	}
	var errs []error
	ids := map[string]bool{}
	for i := range c.Servers {
		s := &c.Servers[i]
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("sinkcatalog: entry %q: "+format, append([]any{s.ID}, a...)...))
		}
		if !idRE.MatchString(s.ID) {
			bad("the id must be lower-case letters, digits and -")
		}
		if ids[s.ID] {
			bad("the id is listed twice")
		}
		ids[s.ID] = true
		if s.Title == "" || s.Source == "" {
			bad("title and source are required")
		}
		if len(s.Releases) == 0 {
			bad("at least one release with a recorded tool list is required")
		}
		for _, r := range s.Releases {
			if r.Version == "" || !fileRE.MatchString(r.ToolList) {
				bad("release %q: a version and a toolList file name are required", r.Version)
			}
		}
		for _, u := range s.Requires.URLs {
			if u == "" {
				bad("a required URL is empty")
			}
		}
		if len(s.Tools) == 0 {
			bad("at least one tool is required")
		}
		if err := s.Upstream.validate(); err != nil {
			bad("upstream: %v", err)
		}
		names := map[string]bool{}
		for j := range s.Tools {
			t := &s.Tools[j]
			if !toolRE.MatchString(t.Name) || names[t.Name] {
				bad("tool %q: the name is not a tool name or is listed twice", t.Name)
			}
			names[t.Name] = true
			if len(t.Hashes) == 0 {
				bad("tool %q: at least one reviewed hash is required", t.Name)
			}
			for _, h := range t.Hashes {
				if !hashRE.MatchString(h) {
					bad("tool %q: hash %q is not 64 lower-case hex digits", t.Name, h)
				}
			}
			d, err := sinkclass.Declaration{
				Class: sinkclass.Class(t.Decl.SinkClass), Derivation: sinkclass.Derivation(t.Decl.Derivation),
				AddressArgs: t.Decl.AddressArgs, ResultUntrustedInput: t.Decl.ResultUntrustedInput, ResultPrivateData: t.Decl.ResultPrivateData,
			}.Normalize()
			if err != nil {
				bad("tool %q: %v", t.Name, err)
				continue
			}
			if d.ResultUntrustedInput == nil || d.ResultPrivateData == nil {
				bad("tool %q: the declaration sets both result legs", t.Name)
			}
			t.Declaration = d
			switch t.Tier {
			case TierAsk:
			case TierAuto:
				if !AutoAllowed(d) {
					bad("tool %q: the auto tier needs a fixed class none, internal or external-low, or the fetch derivation", t.Name)
				}
			default:
				bad("tool %q: the tier must be ask or auto", t.Name)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

// AutoAllowed reports whether a declaration sends at most a small payload in an address or query,
// which the guard bounds: a fixed class other than external-high, or the fetch derivation (a URL to
// an outside host is external-low). Only such a tool may get the auto tier from the catalog.
func AutoAllowed(d sinkclass.Declaration) bool {
	switch d.Derivation {
	case sinkclass.Fixed:
		return d.Class != sinkclass.ExternalHigh
	case sinkclass.Fetch:
		return true
	}
	return false
}

var (
	defOnce sync.Once
	defCat  Catalog
	defErr  error
)

// Default returns the catalog built into the binary. It panics if the embedded file is invalid,
// which the package test rules out.
func Default() Catalog {
	defOnce.Do(func() { defCat, defErr = Parse(catalogYAML) })
	if defErr != nil {
		panic(defErr)
	}
	return defCat
}

// Entry returns the entry with the given id.
func (c Catalog) Entry(id string) (Server, bool) {
	for _, s := range c.Servers {
		if s.ID == id {
			return s, true
		}
	}
	return Server{}, false
}

// Match returns the entry's tool for a tool name and its current pin hash. It is false when the
// entry does not name the tool, or names it with other reviewed hashes.
func (s Server) Match(name, hash string) (Tool, bool) {
	for _, t := range s.Tools {
		if t.Name == name && slices.Contains(t.Hashes, hash) {
			return t, true
		}
	}
	return Tool{}, false
}

// Allows reports whether a server with this URL meets the entry's required config.
func (s Server) Allows(url string) bool {
	return len(s.Requires.URLs) == 0 || slices.Contains(s.Requires.URLs, url)
}
