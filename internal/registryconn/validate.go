// SPDX-License-Identifier: Apache-2.0

package registryconn

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// The login schemes: how the gateway will send the login (route.SchemeBasic, route.SchemeBearer).
const (
	SchemeBasic  = route.SchemeBasic
	SchemeBearer = route.SchemeBearer
)

// DefaultPort is the port of a connection that names none. Only a platform admin saves another port (ADR 0139
// decision 3: the platform admin permits each port other than 443).
const DefaultPort = 443

// Formats are the package formats that a connection can name.
var Formats = []string{"maven", "npm", "pypi", "go", "cargo", "nuget", "rubygems", "composer", "oci", "helm", "generic"}

// The bounds of one connection (the column checks of migration 00163 hold the counts too).
const (
	maxName      = 64
	maxList      = 32
	maxPath      = 512
	maxUser      = 256
	minSecret    = 8
	maxSecret    = 4096
	maxGoPattern = 253
)

// InvalidError is a validation failure. Its message is safe to show, and it never quotes a login.
type InvalidError = catalog.InvalidError

// ErrPlatformAdmin is a change that needs the platform admin: a port other than 443.
var ErrPlatformAdmin = errors.New("only a platform admin can save a port other than 443, " +
	"because the platform admin permits each such port for the install (ADR 0139 decision 3)")

// Input is a connection as an admin enters it.
type Input struct {
	Name          string
	Host          string
	Port          int
	PathPrefixes  []string
	Formats       []string
	DownloadHosts []string
	GoHosts       []string
	Placeholders  []string
	// Scheme is SchemeBasic or SchemeBearer. User is the user name of SchemeBasic; it is not secret.
	Scheme string
	User   string
	// Secret is the password or token. Empty on an update keeps the stored login.
	Secret string
}

func invalid(format string, args ...any) error {
	return &InvalidError{Msg: fmt.Sprintf(format, args...)}
}

// checkHost checks an exact host name: lower case, fully qualified, no IP address, no wildcard. A name that resolves
// to a private address is accepted, because a company registry is often on an internal name (for example
// artifactory.corp.internal). The agent reaches it only inside a range that the platform admin names for the install
// (ADR 0139 decision 3): the NetworkPolicy of the egress path is the fence, not this check. An IP literal is refused,
// and so is a loopback name.
func checkHost(what, h string) error {
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return invalid("%s %q is a loopback name: a registry is never on the loopback address", what, h)
	}
	if err := route.ValidHost(h); err != nil {
		if strings.Contains(err.Error(), "IP literal") {
			return invalid("%s %q is an IP address: enter the DNS name of the registry. A registry at a private "+
				"address works only inside a range that the platform admin names for the install (ADR 0139 decision 3)", what, h)
		}
		return invalid("%s: %v", what, err)
	}
	if len(h) > 253 {
		return invalid("%s %q is longer than 253 characters", what, h)
	}
	// The same rule as the CHECK of the host column (migration 00163), so a bad name is an InvalidArgument and not a
	// database error.
	if !hostName.MatchString(h) {
		return invalid("%s %q is not a DNS name: use labels of a to z, 0 to 9 and \"-\", at most 63 characters each, "+
			"with at least one dot", what, h)
	}
	// A last label of digits only, or of 0x and hex digits, is a short form of an IP address (for example 10.1, 127.1
	// or 10.0x1): many clients read it as one.
	if last := h[strings.LastIndexByte(h, '.')+1:]; strings.Trim(last, "0123456789") == "" ||
		(strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "") {
		return invalid("%s %q is a short form of an IP address: enter the DNS name of the registry", what, h)
	}
	return nil
}

// hostName is the CHECK of the host column of registry_connections (migration 00163).
var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

var (
	placeholderName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	goPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]*(/[A-Za-z0-9._~\-]+)*$`)
)

// Normalize checks in and returns it with defaults set, the host names in lower case and the lists sorted without
// repeats. platformAdmin says whether the caller is a platform admin (only one may save a port other than 443).
// update says whether in changes a stored connection: then an empty Secret keeps the stored login.
func Normalize(in Input, platformAdmin, update bool) (Input, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.Host = strings.ToLower(strings.TrimSpace(in.Host))
	switch {
	case in.Name == "" || len(in.Name) > maxName:
		return in, invalid("name must be 1 to %d characters", maxName)
	case in.Port == 0:
		in.Port = DefaultPort
	case in.Port < 1 || in.Port > 65535:
		return in, invalid("port must be 1 to 65535")
	}
	if in.Port != DefaultPort && !platformAdmin {
		return in, ErrPlatformAdmin
	}
	if err := checkHost("host", in.Host); err != nil {
		return in, err
	}
	var err error
	if in.PathPrefixes, err = list("path prefix", in.PathPrefixes, checkPath); err != nil {
		return in, err
	}
	if in.Formats, err = list("format", in.Formats, func(f string) error {
		if !slices.Contains(Formats, f) {
			return invalid("format %q is not one of %s", f, strings.Join(Formats, ", "))
		}
		return nil
	}); err != nil {
		return in, err
	}
	if in.DownloadHosts, err = list("download host", lower(in.DownloadHosts), func(h string) error {
		if h == in.Host {
			return invalid("download host %q is the host of the registry", h)
		}
		return checkHost("download host", h)
	}); err != nil {
		return in, err
	}
	if in.GoHosts, err = list("Go host", lower(in.GoHosts), func(p string) error {
		if len(p) > maxGoPattern || !goPattern.MatchString(p) || !strings.Contains(strings.SplitN(p, "/", 2)[0], ".") {
			return invalid("Go host %q must be a module path prefix such as go.example.com or go.example.com/team", p)
		}
		return nil
	}); err != nil {
		return in, err
	}
	if in.Placeholders, err = list("placeholder", in.Placeholders, func(n string) error {
		if !placeholderName.MatchString(n) {
			return invalid("placeholder %q must be a variable name: letters, digits and _, not starting with a digit", n)
		}
		return nil
	}); err != nil {
		return in, err
	}
	return in, checkLogin(&in, update)
}

func checkLogin(in *Input, update bool) error {
	in.User = strings.TrimSpace(in.User)
	switch in.Scheme {
	case SchemeBasic:
		if in.User == "" || len(in.User) > maxUser || strings.ContainsAny(in.User, ":\r\n") {
			return invalid("a basic login needs a user name of 1 to %d characters without ':' or a line break", maxUser)
		}
	case SchemeBearer:
		if in.User != "" {
			return invalid("a bearer login has no user name")
		}
	default:
		return invalid("the login scheme must be basic or bearer")
	}
	if in.Secret == "" {
		if update {
			return nil
		}
		return invalid("enter the password or token of the login")
	}
	// The gateway sends the value in a header: printable ASCII with no space (egress.OpenEnvelope checks the same).
	if len(in.Secret) < minSecret || len(in.Secret) > maxSecret {
		return invalid("the password or token must be %d to %d characters", minSecret, maxSecret)
	}
	for i := 0; i < len(in.Secret); i++ {
		if c := in.Secret[i]; c <= ' ' || c >= 0x7f {
			return invalid("the password or token must be printable ASCII with no space")
		}
	}
	return nil
}

func checkPath(p string) error {
	if len(p) > maxPath || !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#%;*[]\\ ") {
		return invalid("path prefix %q must start with / and hold no query, wildcard or space", p)
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "." || seg == ".." {
			return invalid("path prefix %q must not hold . or .. segments", p)
		}
	}
	return nil
}

func lower(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.ToLower(s)
	}
	return out
}

// list trims, drops empty entries, checks each one, and returns them sorted without repeats.
func list(what string, in []string, check func(string) error) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if err := check(s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxList {
		return nil, invalid("at most %d entries of %s", maxList, what)
	}
	return out, nil
}
