// SPDX-License-Identifier: Apache-2.0

// Package koinongateway is the command tree of koinon-gateway (ADR 0088); cmd/koinon-gateway only
// calls Main. It is Koinon's own gateway, MCP path (ADR 0097 step 2, issue 278): an aggregating MCP
// server (package mcpgateway) that follows the gateway State stream of koinon-api, so each replica
// serves the newest config the reconciler published and confirms each revision it applied.
//
// The process holds no database login, no key-encryption key and no Kubernetes API access. Its only
// inputs are the State stream (a bearer token, read from a file on every request), the credential
// files of the MCP targets (a mounted Secret) and its listen addresses. With the egress listener it can also
// hold the hash of the platform probe key (--egress-probe-key-hash-file), and with the sign-in listener the
// hash of the sign-in key (--signin-key-hash-file), never a key itself.
//
// Every flag can also be set by an environment variable: KOINON_ plus the flag name in upper case
// with dashes as underscores (--state-url is KOINON_STATE_URL).
package koinongateway

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/envtools"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/approvalroute"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/environmentroute"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/installid"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpgateway/pgaudit"
	"github.com/stateracloud/koinon/internal/mcpgateway/pgrecords"
	"github.com/stateracloud/koinon/internal/mcpguard"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/memlimit"
	"github.com/stateracloud/koinon/internal/metrics"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/safego"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
)

// mcpPath is where the MCP endpoint is served.
const mcpPath = "/mcp"

// usageFlushLimit bounds the last export at shutdown. The pod's grace period is the shutdown delay,
// the drain timeout and 30 seconds, and the flush runs after the drain, so it must fit in the 30, with the
// trace flush (traceFlushLimit) after it.
const usageFlushLimit = 20 * time.Second

type config struct {
	listenAddr  string
	healthAddr  string
	metricsAddr string

	// modelPath also serves the model path (ADR 0097 step 2, issue 279): the route of each model format,
	// on the same listener. Off, the gateway serves the MCP path only.
	modelPath bool
	// mcpPath serves the MCP path. It is on unless a deployment runs the model path in pods of its own.
	mcpPath bool
	// modelCopies is how many copies serve the model path. Each copy enforces only its share of each budget
	// limit (gateway.Limit.Share; ADR 0097, amendment of 2026-12-11). Required with the model path.
	modelCopies int
	// budgetPushInterval is how often the ledger pushes a new net amount (the reconciler's resync interval). A
	// copy whose share is spent asks the caller to wait this long (ADR 0097, amendment of 2026-12-11). Required
	// with more than one model copy.
	budgetPushInterval time.Duration

	stateURL       string
	stateTokenFile string
	// passportIssuer is the install's passport issuer (ADR 0073 P2.4): the origin of koinon-api's --public-url.
	passportIssuer string
	podUID         string
	// databaseURLFile holds the connection string of the gateway's own database login (role
	// migrations.GatewayRole). Empty: no guard, so org targets are not served (fail closed).
	databaseURLFile string
	// recipientKeyDir is the mounted Secret with the wrapped gateway recipient keys (ADR 0097 decision 12).
	// Empty: the gateway loads no key. wrapping is the gateway's own wrapping key (never the KEK's).
	recipientKeyDir string
	wrapping        wrapping.Config

	// egressAddr serves the forge and registry routes (#1086, package egress) on a listener of their
	// own. Empty: no egress listener.
	egressAddr string
	// actorJWTIssuer and actorJWTCAFile check the Substrate actor JWT: the one issuer the gateway trusts and
	// the PEM bundle that verifies the issuer's TLS certificate.
	actorJWTIssuer string
	actorJWTCAFile string
	// egressRoutesFile holds the platform routes (no org, no credential). Empty: no platform route.
	egressRoutesFile string
	// egressCAFile is a PEM bundle of extra roots that verify the egress upstreams, added to the system
	// roots: a forge with a private CA (ADR 0062). Empty: the system roots only.
	egressCAFile string
	// namespace is Koinon's namespace, and egressAllowedHosts the internal hosts the platform allows:
	// the URL policy that the egress dialer applies to every upstream address.
	namespace          string
	egressAllowedHosts []string
	// egressProbeKeyHashFile holds the hash of the platform probe key ("sha256:<hex>", issue #1787). With it the
	// main listener serves the egress probe route (package proberoute) to koinon-api. Empty: no probe route.
	egressProbeKeyHashFile string

	// signInAddr serves the sign-in listener (package signinroute, issue #1798): the internal call of koinon-api
	// for MCP sign-in. signInKeyHashFile holds the hash of the sign-in key ("sha256:<hex>"). Both or neither.
	signInAddr        string
	signInKeyHashFile string
	// signInCAFile adds a PEM bundle to the system roots of the calls to authorization servers: the code exchange,
	// the registration, the revocation and the refresh of a sign-in (issue #1805).
	signInCAFile string

	// restoreHold holds the gateway (ADR 0107, issue #1358): it is ready without a first State revision
	// (a held reconciler publishes none) and refuses every call on the MCP and model paths and every egress request.
	restoreHold bool

	// maxCallsPerOrg and maxCalls cap the tool calls in flight of this copy: per org, and all orgs together
	// (issue 1359). A call over a cap is refused at once.
	maxCallsPerOrg int
	maxCalls       int
	// replyWriteTimeout bounds the write of one MCP reply to the agent; a tools/call keeps its slot until then.
	replyWriteTimeout time.Duration

	drain time.Duration
	// maxStream is the maximum stream length of the model path (#1835).
	maxStream time.Duration
	// modelMaxCalls and modelMaxMiB cap the model calls in flight of this copy and the bytes that they hold (#1836).
	modelMaxCalls int
	modelMaxMiB   int
	// shutdownDelay is how long the gateway keeps serving after SIGTERM, with /readyz at 503.
	shutdownDelay time.Duration

	// tracing is the opt-in OTLP export of the gateway's spans (issue #1838); off without an endpoint.
	tracing tracingConfig
	// traceExporter replaces the OTLP exporter of tracing (tests only); nil in the binary.
	traceExporter sdktrace.SpanExporter
	// testMCP changes the options of the MCP path before it starts (tests only); nil in the binary. A spec sets an
	// actor check and a passport source with it, so that a call to Koinon's own tool server gets its passport.
	testMCP func(*mcpgateway.Options)
	// usageInterval is how often the model path sends a partial batch of usage records. No flag sets it, so
	// it is zero (the exporter's default of 1 s) in every deployment. A spec sets it longer than the spec, so
	// that only the last flush at shutdown can deliver a record (#1841).
	usageInterval time.Duration

	// held are listeners a spec bound before run starts. It has no flag and is empty in every deployment.
	held heldListeners
}

// heldListeners are open listeners that run serves on instead of binding the address of the same listener. A
// spec binds 127.0.0.1:0 and hands the listener over open, so no other process can take the port between the
// spec's choice of a port and run's start. The address field (listenAddr and the others) still switches the
// listener on and off. A nil field: run binds the address, as in a deployment.
type heldListeners struct {
	main, health, metrics, egress, signIn net.Listener
}

// listen returns held when it is set, and otherwise binds addr.
func listen(ctx context.Context, held net.Listener, addr string) (net.Listener, error) {
	if held != nil {
		return held, nil
	}
	return (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
}

func (c *config) flags(fs *pflag.FlagSet) {
	fs.StringVar(&c.listenAddr, "listen-addr", ":8080", "address of the MCP listener, where agents connect with their gateway key (path "+mcpPath+")")
	fs.StringVar(&c.healthAddr, "health-addr", ":15021", "address of the health listener (/healthz, /readyz); empty disables it")
	fs.StringVar(&c.metricsAddr, "metrics-addr", ":15020", "address of the Prometheus listener (/metrics); empty disables it")
	fs.BoolVar(&c.mcpPath, "mcp-path", true, "serve the MCP path (path "+mcpPath+")")
	fs.BoolVar(&c.modelPath, "model-path", false,
		"also serve the model path: the chat completions and Messages routes, with the usage tap; usage records go to koinon-api over OTLP")
	fs.IntVar(&c.modelCopies, "model-copies", 0,
		"how many copies of koinon-gateway serve the model path (the chart sets it from gateway.model.koinon.replicas); required with --model-path. "+
			"Each copy enforces only its share of each budget limit (the limit divided by this number), so all copies together stay within the limit. More copies than this number can overspend a limit")
	fs.DurationVar(&c.budgetPushInterval, "budget-push-interval", 0,
		"how often the spend ledger pushes a new net budget amount: the reconciler's resync interval (the chart sets it from reconciler.resyncInterval); required with --model-copies above 1. "+
			"A copy whose share of a limit is spent, while the whole limit is not, answers a retryable 429 with this wait")
	fs.StringVar(&c.stateURL, "state-url", "",
		"base URL of koinon-api's internal listener that serves the gateway State stream (for example http://koinon-api.koinon.svc:4318)")
	fs.StringVar(&c.stateTokenFile, "state-token-file", "",
		"file with the projected ServiceAccount token of this pod for that listener (audience of koinon-api; the kubelet refreshes it in place); read on every request, so a refreshed token needs no restart")
	fs.StringVar(&c.passportIssuer, "passport-issuer", "",
		"the install's passport issuer: the origin (scheme and host) of koinon-api's --public-url, for example https://koinon.example.com; "+
			"the gateway signs only a passport payload with this iss; empty signs no passport")
	fs.StringVar(&c.databaseURLFile, "database-url-file", "",
		"file with the Postgres connection string of the gateway's own login (a member of the role "+migrations.GatewayRole+"). "+
			"With it the leak guard runs in the process and org MCP targets are served; without it the gateway serves platform targets only")
	fs.StringVar(&c.recipientKeyDir, "recipient-key-dir", "",
		"directory of the Secret with the gateway's wrapped recipient keys (one file per key ID). With it the gateway unwraps them, checks them against the gateway_recipient_keys rows and reports each loaded; "+
			"it is not ready while a row needs a key it cannot unwrap. The key-wrapping flags (--kek-backend and the --openbao-* or --awskms-* flags) name the gateway's own wrapping key")
	c.wrapping.Flags(fs)
	restorehold.Flag(fs, &c.restoreHold)
	fs.StringVar(&c.podUID, "pod-uid", "", "UID of this pod (the downward API field metadata.uid): the base of this process's copy id on the State stream, to which a random boot nonce is appended; koinon-api accepts a copy id only for the pod whose token sends it")
	fs.StringVar(&c.egressAddr, "egress-addr", "",
		"address of the egress listener that serves the forge and registry routes at "+egress.PathPrefix+"<host>[:port]/<path>; empty disables it")
	fs.StringVar(&c.actorJWTIssuer, "actor-jwt-issuer", "",
		"the one issuer of Substrate actor JWTs that the egress routes trust (an https URL, for example https://idp.ate-system.svc); never taken from a token")
	fs.StringVar(&c.actorJWTCAFile, "actor-jwt-ca-file", "",
		"PEM file of the CAs that verify the TLS certificate of the Substrate actor JWT issuer; only these roots are used, and the check cannot be skipped")
	fs.StringVar(&c.egressRoutesFile, "egress-routes-file", "",
		"JSON file of the platform egress routes, which every org may use: no org and no credential. Empty: only the routes of Koinon state")
	fs.StringVar(&c.egressCAFile, "egress-ca-file", "",
		"PEM file of extra CA roots, added to the system roots, that verify the egress upstreams (a forge with a private CA). Empty: the system roots only")
	fs.StringVar(&c.namespace, "namespace", "", "Koinon's namespace: the egress routes never reach a Service in it")
	fs.StringSliceVar(&c.egressAllowedHosts, "egress-allowed-hosts", nil,
		"internal hosts (names, IPs or CIDRs, optionally with a port) that the egress routes may reach although they are internal")
	fs.StringVar(&c.egressProbeKeyHashFile, "egress-probe-key-hash-file", "",
		"file with the hash (sha256:<hex>) of the platform key that koinon-api sends to the egress probe route "+proberoute.Path+
			" on the main listener; the gateway never holds the key itself. Needs --egress-addr. Empty: no probe route")
	fs.StringVar(&c.signInAddr, "signin-addr", "",
		"address of the sign-in listener, where koinon-api sends its MCP sign-in calls (code exchange, registration, revocation); needs --signin-key-hash-file. Empty disables it")
	fs.StringVar(&c.signInKeyHashFile, "signin-key-hash-file", "",
		"file with the hash (sha256:<hex>) of the sign-in key that koinon-api sends to the sign-in listener; the gateway never holds the key itself. Read at start and on each call")
	fs.StringVar(&c.signInCAFile, "signin-ca-file", "",
		"PEM bundle of extra CA roots, added to the system roots, for the calls to authorization servers of an MCP sign-in (code exchange, registration, revocation, refresh). Empty: the system roots only")
	fs.DurationVar(&c.shutdownDelay, "shutdown-delay", 5*time.Second,
		"on SIGTERM /readyz turns 503 at once and the gateway keeps serving for this long, so the Service and clients stop sending requests to it; then it drains")
	fs.IntVar(&c.maxCallsPerOrg, "max-calls-per-org", mcpgateway.DefaultMaxCallsPerOrg,
		"the most MCP tool calls of one org that this copy runs at the same time; a call over it is refused at once, before it reaches the MCP server")
	fs.IntVar(&c.maxCalls, "max-calls", mcpgateway.DefaultMaxCalls,
		"the most MCP tool calls of all orgs that this copy runs at the same time; a call holds its slot while it reads (at most 4 MiB), decodes and scrubs its reply and writes it to the agent")
	fs.DurationVar(&c.replyWriteTimeout, "reply-write-timeout", mcpgateway.DefaultReplyWriteTimeout,
		"the longest time the gateway takes to write one MCP reply to the agent, from its first byte; at the bound it closes the connection and the call's slot frees")
	fs.DurationVar(&c.drain, "drain-timeout", defaultDrain,
		"on SIGTERM the gateway refuses new requests, then lets calls in flight finish for up to this long; with the MCP path it must be at least "+mcpgateway.MinDrain.String()+" (the call timeout twice), with the model path at least --max-stream")
	fs.DurationVar(&c.maxStream, "max-stream", modelgateway.MaxStream,
		"the longest a model call may take, from its arrival to the end of its answer; at the bound the gateway ends it with an error in the API's shape")
	c.tracing.flags(fs)
	fs.IntVar(&c.modelMaxCalls, "model-max-calls", modelgateway.DefaultMaxCalls,
		"the most model calls that this copy serves at the same time, open streams included; a call over it gets 503 with Retry-After, before the provider is called")
	fs.IntVar(&c.modelMaxMiB, "model-max-mib", modelgateway.DefaultMaxBytes>>20,
		"the byte budget of the model path of this copy, in MiB: request bodies, JSON answers that the gateway reads whole and open stream events, of all calls together; "+
			"a request body that does not fit gets 503 with Retry-After, and an answer that does not fit passes through as it comes. From "+strconv.Itoa(modelgateway.MinMaxBytes>>20)+" to "+strconv.Itoa(1<<20))
}

// defaultDrain is the default --drain-timeout: the longer of the MCP drain minimum and the maximum stream length of
// the model path, and a margin.
const defaultDrain = max(mcpgateway.MinDrain, modelgateway.MaxStream) + 30*time.Second

// validate holds the rules between flags, which cobra's required-flag check does not know.
func (c *config) validate() error {
	if c.stateURL == "" || c.stateTokenFile == "" {
		return errors.New("--state-url and --state-token-file are required: the gateway has no config without the State stream")
	}
	if c.passportIssuer != "" && passport.IssuerOf(c.passportIssuer) != c.passportIssuer {
		return fmt.Errorf("--passport-issuer %q must be an origin: an http or https URL with a host and nothing after it", c.passportIssuer)
	}
	if c.podUID == "" {
		return errors.New("--pod-uid is required (the chart passes the pod UID from the downward API as POD_UID): koinon-api binds each copy id to the UID of the pod whose token calls it")
	}
	u, err := url.Parse(c.stateURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return errors.New("--state-url must be an http(s) URL with a host")
	}
	if c.listenAddr == "" {
		return errors.New("--listen-addr must not be empty")
	}
	if !c.mcpPath && !c.modelPath {
		return errors.New("--mcp-path=false needs --model-path: the gateway would serve nothing")
	}
	if c.modelPath && c.modelCopies < 1 {
		return fmt.Errorf("--model-copies must be at least 1 with --model-path (got %d): each copy enforces its share of a budget limit, so it must know how many copies there are", c.modelCopies)
	}
	if c.modelPath && c.modelCopies > 1 && c.budgetPushInterval < time.Second {
		return fmt.Errorf("--budget-push-interval must be at least 1s with --model-copies above 1 (got %s): a copy whose budget share is spent tells the caller to wait that long", c.budgetPushInterval)
	}
	// The model and MCP listeners check the actor JWT too (issue #1489), so the check needs its flags also
	// in a pod without the egress listener.
	if err := c.validateActorToken(); err != nil {
		return err
	}
	if c.egressAddr != "" {
		if c.namespace == "" {
			return errors.New("--egress-addr needs --namespace: the egress dialer refuses Koinon's own Services")
		}
		if c.egressAddr == c.listenAddr {
			return errors.New("--egress-addr must differ from --listen-addr")
		}
		if err := catalog.ValidateAllowedHosts(c.egressAllowedHosts); err != nil {
			return fmt.Errorf("--egress-allowed-hosts: %w", err)
		}
	}
	if c.egressProbeKeyHashFile != "" && c.egressAddr == "" {
		return errors.New("--egress-probe-key-hash-file needs --egress-addr: the probe tests the upstream leg of the egress routes")
	}
	if err := c.validateSignIn(); err != nil {
		return err
	}
	if c.shutdownDelay < 0 {
		return errors.New("--shutdown-delay must not be negative")
	}
	if c.drain <= 0 {
		return errors.New("--drain-timeout must be positive")
	}
	if c.maxCallsPerOrg < 1 || c.maxCalls < 1 {
		return errors.New("--max-calls-per-org and --max-calls must be at least 1: the gateway has no unbounded mode")
	}
	if c.replyWriteTimeout <= 0 {
		return errors.New("--reply-write-timeout must be positive: the gateway has no unbounded mode")
	}
	if c.maxCallsPerOrg > c.maxCalls {
		return fmt.Errorf("--max-calls-per-org (%d) must not be more than --max-calls (%d): one org could then take every slot", c.maxCallsPerOrg, c.maxCalls)
	}
	// A tool call is never retried. It may wait up to the call timeout for a person's approval and then run
	// upstream for up to the call timeout. A shorter drain cuts a call that is still running when a rollout
	// starts (issue 1347).
	if c.mcpPath && c.drain < mcpgateway.MinDrain {
		return fmt.Errorf("--drain-timeout (%s) must be at least %s (the MCP call timeout twice: approval wait and upstream call): a call in flight at SIGTERM would be cut", c.drain, mcpgateway.MinDrain)
	}
	if c.maxStream <= 0 {
		return errors.New("--max-stream must be positive: the gateway has no unbounded mode")
	}
	// A model call is bounded by the maximum stream length, and the drain lets every call in flight end (#1835).
	if c.modelPath && c.drain < c.maxStream {
		return fmt.Errorf("--drain-timeout (%s) must be at least --max-stream (%s), the maximum stream length: a model call in flight at SIGTERM would be cut", c.drain, c.maxStream)
	}
	// The caps of the model path (#1836). One call alone must fit with its largest request body and buffered answer.
	if c.modelMaxCalls < 1 {
		return errors.New("--model-max-calls must be at least 1: the gateway has no unbounded mode")
	}
	if c.modelMaxMiB < modelgateway.MinMaxBytes>>20 || c.modelMaxMiB > 1<<20 {
		return fmt.Errorf("--model-max-mib (%d) must be from %d to %d: one call must fit with its largest request body and buffered answer",
			c.modelMaxMiB, modelgateway.MinMaxBytes>>20, 1<<20)
	}
	return c.tracing.validate()
}

// validateSignIn checks the flags of the sign-in listener (issue #1798): it is never served without the hash of
// its key, and it has a port of its own.
func (c *config) validateSignIn() error {
	if _, err := mcpsignin.TLSConfig(c.signInCAFile); err != nil {
		return fmt.Errorf("--signin-ca-file: %w", err)
	}
	switch {
	case c.signInAddr == "" && c.signInKeyHashFile == "":
		return nil
	case c.signInAddr == "":
		return errors.New("--signin-key-hash-file needs --signin-addr: the key is for the sign-in listener")
	case c.signInKeyHashFile == "":
		return errors.New("--signin-addr needs --signin-key-hash-file: the sign-in listener is never served open")
	}
	port, err := addrPort(c.signInAddr)
	if err != nil {
		return fmt.Errorf("--signin-addr: %w", err)
	}
	// Every listener of the process, so a shared port is refused here and not at the bind after the main
	// listener is up. An empty address (a listener that is off) has no port and is skipped.
	for _, other := range []string{c.listenAddr, c.egressAddr, c.healthAddr, c.metricsAddr} {
		// ":8080" and "0.0.0.0:8080" are one port: compare the ports, not the address strings.
		if p, err := addrPort(other); err == nil && p == port {
			return errors.New("--signin-addr must differ from --listen-addr, --egress-addr, --health-addr and --metrics-addr: the sign-in listener has a port of its own")
		}
	}
	return nil
}

// addrPort returns the port of a listen address (host:port, the host may be empty).
func addrPort(addr string) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "", fmt.Errorf("%q is not a listen address (host:port)", addr)
	}
	return port, nil
}

// validateActorToken checks the flags of the Substrate actor JWT check (ADR 0120, amendment for issue #1386).
func (c *config) validateActorToken() error {
	if c.actorJWTIssuer == "" || c.actorJWTCAFile == "" {
		return errors.New("--actor-jwt-issuer and --actor-jwt-ca-file are required: the gateway trusts one issuer and checks its TLS with that CA bundle")
	}
	return nil
}

// NewRootCommand returns the koinon-gateway command.
func NewRootCommand() *cobra.Command {
	c := &config{}
	cmd := &cobra.Command{
		Use:   "koinon-gateway",
		Short: "Koinon's gateway, MCP path",
		Long: "koinon-gateway serves the MCP path of Koinon's gateway (ADR 0097 step 2): agents connect with their gateway key, " +
			"and the gateway forwards each tool call to the MCP server that owns the tool, after the grant check and the guard. " +
			"It follows the State stream of koinon-api for its config and holds no key-encryption key. Its only database access is the leak guard's own login (--database-url-file).\n\n" +
			"Every flag can also be set by an environment variable: KOINON_ plus the flag name in upper case with " +
			"dashes as underscores (--state-url is KOINON_STATE_URL). Secrets are read from files, never from flags.",
		Args:    cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error { return c.validate() },
		RunE:    func(cmd *cobra.Command, _ []string) error { return run(cmd.Context(), *c) },
	}
	cli.Bind(cmd, cli.NewViper())
	cli.AllowEnv(cmd, "KOINON_MEMORY_LIMIT_BYTES")
	c.flags(cmd.Flags())
	cmd.AddCommand(newKeysCommand())
	cmd.AddCommand(newEgressCalloutCommand())
	cli.EnvAlias(cmd, "pod-uid", "POD_UID")
	cli.EnvAlias(cmd, "namespace", "POD_NAMESPACE")
	for _, n := range []string{"state-url", "state-token-file"} {
		if err := cmd.MarkFlagRequired(n); err != nil {
			panic(fmt.Sprintf("koinon-gateway: %v", err))
		}
	}
	return cmd
}

// Main runs koinon-gateway with args and returns the process exit code.
func Main(ctx context.Context, args []string) int {
	if limit := memlimit.Apply(); limit > 0 {
		slog.Info("memory soft limit set", "bytes", limit)
	}
	return cli.Execute(ctx, NewRootCommand(), args)
}

// readToken reads the bearer token from file, trimmed of the trailing newline.
func readToken(file string) (string, error) {
	return readSecretFile(file, "the pod's ServiceAccount token")
}

// readSecretFile reads a secret from file, trimmed. An error names the file, never its content.
func readSecretFile(file, what string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return "", fmt.Errorf("read %s: %w", what, err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("the file of %s is empty", what)
	}
	return t, nil
}

func run(ctx context.Context, cfg config) error {
	// Every log line of the process goes through the scrub of the MCP credentials the gateway opens
	// (#1174): the audit line, the guard, the key loader and the State stream client too.
	credScrub := mcpgateway.NewCredentialScrub()
	log := slog.New(credScrub.Handler(slog.Default().Handler()))
	if _, err := readToken(cfg.stateTokenFile); err != nil {
		return err // fail at start, not on the first request
	}
	// The spans of the model and MCP paths go through the same scrub. Off (no --trace-endpoint), tr.tracer is nil
	// and no span is made. The queued spans are flushed last, after the usage records (traceFlushLimit).
	tr, err := newGatewayTracing(cfg.tracing, credScrub, cfg.traceExporter)
	if err != nil {
		return err
	}
	defer func() {
		if err := tr.shutdown(ctx); err != nil {
			log.Warn("the last trace export did not finish", "error", err)
		}
	}()
	reg := metrics.NewRegistry()
	// The egress keys and routes load before any listener starts: a bad key directory or route file
	// stops the start, not a gateway that is half up.
	sub, err := newSubstrateIdentity(ctx, cfg)
	if err != nil {
		return err
	}
	eg, egState, err := newEgress(ctx, cfg, sub, reg, log, credScrub.Record)
	if err != nil {
		return err
	}
	gopts := mcpgateway.Options{
		Metrics: mcpgateway.NewMetrics(reg),
		Tracer:  tr.tracer,
		Audit:   logAudit{log: log},
		Logger:  log,
		Scrub:   credScrub,
		// The caps on calls in flight (issue 1359); validate checked them.
		MaxCallsPerOrg: cfg.maxCallsPerOrg,
		MaxCalls:       cfg.maxCalls,
		// The bound on the write of each reply to the agent; validate checked it. It is per response, not
		// the listener's WriteTimeout, which would also cut a call (up to MinDrain) before its reply starts.
		ReplyWriteTimeout: cfg.replyWriteTimeout,
	}
	if sub != nil && cfg.mcpPath {
		if gopts.Actors, err = sub.identifier(actortoken.AudienceMCP); err != nil {
			return err
		}
	}
	copyID, err := stateclient.NewCopyID(cfg.podUID)
	if err != nil {
		return err
	}
	// The passport signer's gauge, in every setup; the keyed MCP setup below gives it the keeper.
	signer := newSignerReady(cfg.passportIssuer, reg)
	// The sealed credentials of the State (slice 1d of #1610) come from koinon-api, under this copy's id.
	credClient, err := credentialroute.NewClient(credentialroute.ClientConfig{
		URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) }, CopyID: copyID,
	})
	if err != nil {
		return err
	}
	var (
		fetched *credfetch.Store
		scRef   atomic.Pointer[stateclient.Client]
	)
	// The guard serves the MCP path only: a pod that runs the model path alone opens no database login.
	var keys *gatewaykeys.Loader
	// guardLoad is the guard's database check; nil when the pod runs no guard. /readyz asks it.
	var guardLoad loadChecker
	// signInBackend redeems the code of an MCP sign-in and registers a client by DCR (issue #1799). It needs
	// the database login and the keys; without them the sign-in listener answers 501 to these calls.
	var signInBackend signinroute.Backend
	if cfg.mcpPath && cfg.databaseURLFile != "" {
		// A call the guard holds for a person is parked through koinon-api (#1301): koinon-api records the
		// approval, and the gateway's database login has no right on approvals.
		approvals, err := approvalroute.NewClient(approvalroute.ClientConfig{
			URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) },
		})
		if err != nil {
			return err
		}
		// The environment_request tool (ADR 0129 decision 4) asks koinon-api over the same route and token.
		envRoute, err := environmentroute.NewClient(environmentroute.ClientConfig{
			URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) },
		})
		if err != nil {
			return err
		}
		gopts.Builtins = map[string]mcpgateway.Builtin{gateway.BuiltinEnvironment: envtools.New(envRoute)}
		guard, audit, pool, err := openGuard(ctx, cfg.databaseURLFile, approvals.Approve, log, reg)
		if err != nil {
			return err
		}
		defer pool.Close()
		guardLoad = guard
		gopts.Guard, gopts.Audit = guard, multiAudit{logAudit{log: log}, audit}
		// The per-run idempotency records of MCP writes (#1899), shared by all copies through the database.
		records := pgrecords.New(pool)
		gopts.Records = records
		go records.RunPruner(ctx, time.Hour, log)
		if cfg.recipientKeyDir != "" {
			// The passport mint signs with the current key of the keeper (ADR 0073 P2.4).
			var keeper *passportkeys.Keeper
			if keys, keeper, err = startRecipientKeys(ctx, cfg, pool, reg, log); err != nil {
				return err
			}
			signer.keeper.Store(keeper)
			minter, err := newPassportMinter(cfg, copyID, pool, keeper, log)
			if err != nil {
				return err
			}
			if minter != nil {
				gopts.Passports = newPassportSource(minter, keeper)
			}
			// Sealed MCP credentials (mcpv2- files) open with these keys; a refused one is counted. An org's server
			// with no static credential gets the token of its sign-in, when it has one (ADR 0096 A1.5, #1800).
			static := mcpgateway.StaticCredentials{Keys: keys.Keyring, OnOpenFailure: keys.CountFailure}
			// The active gateway key, which refreshed and redeemed sign-in tokens are sealed to. It is read again on
			// the interval of koinon-api.
			active := &gatewaykeys.PublicKeys{}
			safego.Go(ctx, log, "signin-public-key", func(ctx context.Context) {
				active.Run(ctx, pool, func(format string, args ...any) { log.Warn(fmt.Sprintf(format, args...)) })
			})
			// The client-assertion keys of private_key_jwt clients (#1806): their own keeper and rotation.
			assertionKeys := startAssertionKeys(ctx, pool, keys, log)
			delivery, err := signInDelivery(cfg, pool, keys, active, assertionKeys, reg, log)
			if err != nil {
				return err
			}
			gopts.Credentials = mcpgateway.SignInCredentials{Static: static, SignIns: delivery}
			// The forge credentials of the egress routes (#1086 part C) open with the same keys. The State names
			// each by org ID, ID and hash; the copy fetches the envelope from koinon-api, checks the hash,
			// opens it, and acks the revision only then (slice 1d of #1610). A pod without keys refuses every
			// credentialed route (credential_unavailable).
			if eg != nil {
				fetched = credfetch.New(credfetch.Config{
					Fetcher: credClient,
					Verify:  verifyCredential(keys.Keyring),
					// A retry never holds a revision apply longer than an apply may take.
					RetryTimeout: stateclient.DefaultApplyTimeout,
					OnChange: func() {
						if c := scRef.Load(); c != nil {
							c.FaultsChanged()
						}
					},
					Log: log,
				})
				eg.SetCredentials(egress.SealedCredentials{Keys: keys.Keyring, Envelopes: fetched, OnOpenFailure: keys.CountFailure})
			}
			if cfg.signInAddr != "" {
				if signInBackend, err = signInGateway(cfg, pool, keys, active, assertionKeys, log); err != nil {
					return err
				}
			}
		}
	}
	// The load suite's keys, in a build with the tag "load" only (loadkeys_on.go); nil in every other build.
	if c := loadCredentials(); keys == nil && c != nil {
		gopts.Credentials = c
	}
	if cfg.testMCP != nil {
		cfg.testMCP(&gopts)
	}
	if cfg.mcpPath {
		noteSigner(log, gopts.Passports)
	}
	gw := mcpgateway.New(gopts)
	var (
		mg        *modelgateway.Gateway
		exp       *usagewire.Exporter
		modelHalf gateway.ModelPathGateway
	)
	if cfg.modelPath {
		exp = usagewire.NewExporter(usagewire.ExporterOptions{
			URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) }, Logger: log,
			Interval: cfg.usageInterval,
		})
		mopts := modelgateway.Options{
			Sink: exp.Record, Metrics: modelgateway.NewMetrics(reg), Tracer: tr.tracer,
			Logger: log,
			// Each provider key the model path reads goes into the scrub of every log line and span (#1221).
			Scrub: credScrub.Record,
			// Each copy enforces its share of each budget limit (#1778).
			Copies: cfg.modelCopies,
			// Each call ends at the bound, so the drain (at least the bound) never cuts one (#1835).
			MaxStream: cfg.maxStream,
			// The caps of the copy: a call over one gets 503 with Retry-After (#1836).
			MaxCalls: cfg.modelMaxCalls, MaxBytes: int64(cfg.modelMaxMiB) << 20,
			// A copy whose share is spent asks the caller to wait for the next push of the ledger.
			PushInterval: cfg.budgetPushInterval,
		}
		if sub != nil {
			if mopts.Actors, err = sub.identifier(actortoken.AudienceModel); err != nil {
				return err
			}
		}
		mg = modelgateway.New(mopts)
		modelHalf = mg
		// A dropped record is a lost charge: both numbers are visible to an operator (ADR 0023: no labels).
		reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "koinon_gateway_usage_records_dropped_total",
			Help: "Usage records the exporter dropped (queue full or refused by the receiver).",
		}, func() float64 { return float64(exp.Dropped()) }))
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "koinon_gateway_usage_records_queued",
			Help: "Usage records that wait for export.",
		}, func() float64 { return float64(exp.Queued()) }))
	}
	var mcpHalf gateway.MCPGateway
	if cfg.mcpPath {
		mcpHalf = gw
	}
	scfg := stateclient.Config{
		URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) },
		CopyID: copyID, MCP: mcpHalf, Model: modelHalf, Metrics: stateclient.NewMetrics(reg), Log: log,
	}
	switch {
	case egState != nil:
		scfg.Egress = egState
	case sub != nil:
		// No egress listener: each revision still fills the actor table of the model and MCP listeners.
		scfg.Egress = egress.ActorState{Actors: sub.actors}
	}
	scfg.Credentials = stateCredentials(fetched, eg != nil, mcpHalf != nil, log)
	sc, err := stateclient.New(scfg)
	if err != nil {
		return err
	}
	scRef.Store(sc)
	// The metrics listener serves until run returns, not only until SIGTERM (#1878): the drain and the last flush of
	// the usage export come after it, and the records they drop are the figures an alert reads.
	metricsCtx, stopMetrics := context.WithCancel(context.WithoutCancel(ctx))
	defer stopMetrics()
	if cfg.held.metrics != nil && cfg.metricsAddr != "" {
		metrics.ServeListener(metricsCtx, cfg.held.metrics, reg, log)
	} else if err := metrics.Serve(metricsCtx, cfg.metricsAddr, reg, log); err != nil {
		return err
	}

	// The health listener outlives SIGTERM, as agentd's does: a liveness probe that fails while the
	// gateway drains would get the pod killed. /readyz answers 503 from the signal on, so the pod
	// leaves the Service first.
	healthCtx, stopHealth := context.WithCancel(context.WithoutCancel(ctx))
	defer stopHealth()
	var keyReady keyReadier
	if keys != nil {
		keyReady = keys
	}
	if err := serveHealth(healthCtx, ctx, cfg.healthAddr, cfg.held.health, func() bool {
		return podReady(guardLoad, keyReady, copyCurrent(cfg.restoreHold, sc.Current))
	}, nil, log); err != nil {
		return err
	}

	mux := http.NewServeMux()
	if err := mountEgressProbe(mux, cfg, eg, log); err != nil {
		return err
	}
	if cfg.mcpPath {
		mux.Handle(mcpPath, heldRefuse(cfg.restoreHold, gw.Handler()))
	}
	if mg != nil {
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, heldRefuse(cfg.restoreHold, mg.Handler()))
		}
	}
	ln, err := listen(ctx, cfg.held.main, cfg.listenAddr)
	if err != nil {
		return fmt.Errorf("MCP listener: %w", err)
	}
	// net/http writes handler panics and connection errors to ErrorLog; route them through the scrub. No
	// WriteTimeout: it runs from the request and would cut a tool call (up to MinDrain) before its reply
	// starts. The MCP path bounds the write of each reply itself (--reply-write-timeout).
	// A listener for actors: the gateway refuses connection upgrades on it (gateway.RefuseUpgrades).
	srv := &http.Server{
		Handler: gateway.RefuseUpgrades(mux), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	served := make(chan error, 3)
	safego.Go(ctx, log, "mcp-listener", func(context.Context) { served <- srv.Serve(ln) })
	egSrv, err := serveEgress(ctx, cfg, eg, log, served)
	if err != nil {
		_ = srv.Close()
		return err
	}
	signIn, signInSrv, err := serveSignIn(ctx, cfg, signInBackend, log, served)
	if err != nil {
		_ = srv.Close()
		if egSrv != nil {
			_ = egSrv.Close()
		}
		return err
	}
	safego.Go(ctx, log, "mcp-sweep", func(ctx context.Context) {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				gw.Sweep()
			}
		}
	})
	// The exporter outlives the listener: a call that finishes during the drain still writes its record.
	expCtx, stopExport := context.WithCancel(context.WithoutCancel(ctx))
	defer stopExport()
	if exp != nil {
		safego.Go(expCtx, log, "usage-export", func(ctx context.Context) { exp.Run(ctx, min(cfg.drain, usageFlushLimit)) })
	}
	safego.Go(ctx, log, "state-stream", func(ctx context.Context) { _ = sc.Run(ctx) })
	if fetched != nil {
		// A credential with a transient fault is fetched again until it clears.
		safego.Go(ctx, log, "credential-fetch-retry", fetched.Run)
	}
	log.Info("starting koinon-gateway", "version", project.Version, "listen", ln.Addr().String(), "copy", copyID)

	select {
	case err := <-served:
		if egSrv != nil {
			_ = egSrv.Close()
		}
		if signInSrv != nil {
			_ = signInSrv.Close()
		}
		_ = srv.Close()
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listener: %w", err)
		}
		return nil
	case <-ctx.Done():
	}
	// Endpoint removal lags behind SIGTERM: /readyz is 503 already, and the gateway keeps serving
	// until the Service and the clients have stopped sending requests here.
	log.Info("shutdown delay before the drain", "delay", cfg.shutdownDelay.String())
	time.Sleep(cfg.shutdownDelay)
	// Drain: new requests get 503 and the pool retires; a call in flight finishes first.
	log.Info("draining koinon-gateway", "timeout", cfg.drain.String())
	gw.Drain()
	if eg != nil {
		eg.Drain()
	}
	if mg != nil {
		mg.Drain()
	}
	if signIn != nil {
		signIn.Drain()
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.drain)
	defer cancel()
	egDone := make(chan struct{})
	if egSrv == nil {
		close(egDone)
	} else {
		// The egress listener drains with the MCP listener, under the same deadline.
		safego.Go(sctx, log, "egress-drain", func(ctx context.Context) {
			defer close(egDone)
			if err := egSrv.Shutdown(ctx); err != nil {
				_ = egSrv.Close()
				log.Warn("drain deadline passed: open egress requests were closed", "err", err)
			}
		})
	}
	signInDone := make(chan struct{})
	if signInSrv == nil {
		close(signInDone)
	} else {
		// The sign-in listener drains with the MCP listener, under the same deadline.
		safego.Go(sctx, log, "signin-drain", func(ctx context.Context) {
			defer close(signInDone)
			if err := signInSrv.Shutdown(ctx); err != nil {
				_ = signInSrv.Close()
				log.Warn("drain deadline passed: open sign-in calls were closed", "err", err)
			}
		})
	}
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
		log.Warn("drain deadline passed: open requests were closed", "err", err)
	}
	<-egDone
	<-signInDone
	if exp != nil {
		// Run flushes what is queued once its context ends; wait for it so the last records reach the ledger.
		stopExport()
		<-exp.Done()
	}
	stopHealth()
	stopMetrics()
	log.Info("stopped koinon-gateway")
	return nil
}

// newEgress builds the gateway of the forge and registry routes when cfg names an egress listener, and
// returns nil when it does not. It loads the actor token keys and the platform routes, and returns
// the applier that merges the org routes of each State revision with them.
func newEgress(ctx context.Context, cfg config, sub *substrateIdentity, reg prometheus.Registerer, log *slog.Logger, scrub func(kind credkind.Kind, org string, values ...string)) (*egress.Gateway, *egress.StateRoutes, error) {
	if cfg.egressAddr == "" {
		return nil, nil, nil
	}
	if sub == nil {
		return nil, nil, errors.New("the Substrate actor token check is not set up")
	}
	ident, err := sub.identifier(actortoken.AudienceEgress)
	if err != nil {
		return nil, nil, err
	}
	actors := sub.actors
	// GatewayDialContext resolves each route host once, as an absolute name, and refuses Koinon's own
	// namespace by name and internal addresses by address.
	roots, err := egressRoots(cfg.egressCAFile)
	if err != nil {
		return nil, nil, err
	}
	policy := catalog.URLPolicy{Namespace: cfg.namespace, AllowedHosts: cfg.egressAllowedHosts}
	eg, err := egress.New(egress.Options{
		Identifier: ident,
		RootCAs:    roots,
		Dial:       policy.GatewayDialContext(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}),
		// A host pattern route never gets the allowed internal hosts (ADR 0129 decision 2).
		PatternDial: catalog.URLPolicy{Namespace: cfg.namespace}.GatewayDialContext(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}),
		Metrics:     egress.NewMetrics(reg),
		Log:         log,
		// Each credential the gateway attaches is masked in its log lines too.
		Scrub: scrub,
		// A held gateway is deny-all on the egress listener too (ADR 0107, issue #1390).
		Held: cfg.restoreHold,
	})
	if err != nil {
		return nil, nil, err
	}
	// The platform file is the table until the first State revision; then each revision merges its org
	// routes with it (egress.StateRoutes). Without a file and before a revision, every request is
	// refused (no_table).
	st := &egress.StateRoutes{Gateway: eg, Actors: actors}
	if cfg.egressRoutesFile != "" {
		t, err := egress.LoadPlatformRoutes(cfg.egressRoutesFile)
		if err != nil {
			return nil, nil, err
		}
		st.Platform = t
		eg.Apply(t)
	}
	log.Info("egress routes loaded", "platform_routes", cfg.egressRoutesFile != "")
	return eg, st, nil
}

// mountEgressProbe serves the egress probe route (issue #1787) on mux when cfg names the hash of the probe
// key. It reads the hash once, so a missing or bad file stops the start; the handler reads it again on each
// request, so a new key needs no restart. A held gateway answers the probe with 503 held (egress.Gateway.Probe).
func mountEgressProbe(mux *http.ServeMux, cfg config, eg *egress.Gateway, log *slog.Logger) error {
	if cfg.egressProbeKeyHashFile == "" || eg == nil {
		return nil
	}
	if _, err := proberoute.ReadKeyHash(cfg.egressProbeKeyHashFile); err != nil {
		return err
	}
	h, err := proberoute.NewHandler(proberoute.HandlerConfig{
		Probe:   eg.Probe,
		KeyHash: func() (string, error) { return proberoute.ReadKeyHash(cfg.egressProbeKeyHashFile) },
		Log:     log,
	})
	if err != nil {
		return err
	}
	mux.Handle(proberoute.Path, h)
	log.Info("egress probe route on the main listener", "path", proberoute.Path)
	return nil
}

// substrateIdentity is the Substrate actor JWT check of the process (issue #1489): one verifier, whose
// issuer key cache every listener shares, and one actor table, which each State revision fills. Each
// listener gets its own audience (identifier).
type substrateIdentity struct {
	verifier *actortoken.SubstrateVerifier
	actors   *route.ActorTable
}

// newSubstrateIdentity returns the Substrate check. It does not
// contact the issuer: the verifier reads the issuer's keys on the first token, and ctx bounds those reads.
//
// The key policy (ADR 0120 amendment of 2026-11-27): the verifier refetches the issuer's keys at most once
// a minute (actortoken.KeyRefetchInterval) and uses them for at most actortoken.KeyMaxAge (10 minutes).
// When the issuer is down for longer, every actor JWT is refused with 503 on every listener until it
// is back. That is fail closed by design: a key the issuer has withdrawn must not stay valid.
func newSubstrateIdentity(ctx context.Context, cfg config) (*substrateIdentity, error) {
	ver, err := actortoken.NewSubstrateVerifier(ctx, actortoken.SubstrateConfig{
		Issuer: cfg.actorJWTIssuer, CAFile: cfg.actorJWTCAFile, Audience: actortoken.AudienceEgress,
	})
	if err != nil {
		return nil, err
	}
	return &substrateIdentity{verifier: ver, actors: &route.ActorTable{}}, nil
}

// identifier is the check of the listener of audience.
func (s *substrateIdentity) identifier(audience string) (*route.SubstrateIdentifier, error) {
	v, err := s.verifier.WithAudience(audience)
	if err != nil {
		return nil, err
	}
	return route.NewSubstrateIdentifier(v, s.actors)
}

// egressRoots is the system roots plus the certificates of the PEM file at path, or nil (the system
// roots) when path is empty. A file without a certificate stops the start: the operator named it for
// a reason.
func egressRoots(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(path) //nolint:gosec // an operator's flag
	if err != nil {
		return nil, fmt.Errorf("--egress-ca-file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("--egress-ca-file: %s holds no PEM certificate", path)
	}
	return pool, nil
}

// serveEgress starts the egress listener of eg, and returns nil when eg is nil. The listener's end is
// sent to served.
func serveEgress(ctx context.Context, cfg config, eg *egress.Gateway, log *slog.Logger, served chan<- error) (*http.Server, error) {
	if eg == nil {
		return nil, nil
	}
	ln, err := listen(ctx, cfg.held.egress, cfg.egressAddr)
	if err != nil {
		return nil, fmt.Errorf("egress listener: %w", err)
	}
	// The handler is served as it is, never through a ServeMux: a mux cleans the path, and the gate
	// must see the path the guest sent so it can refuse one that is not canonical. A listener for actors: the
	// gateway refuses connection upgrades on it (gateway.RefuseUpgrades), which leaves the path as it is.
	srv := &http.Server{
		Handler: gateway.RefuseUpgrades(eg.Handler()), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	safego.Go(ctx, log, "egress-listener", func(context.Context) { served <- srv.Serve(ln) })
	log.Info("egress listener started", "listen", ln.Addr().String())
	return srv, nil
}

// serveSignIn starts the sign-in listener (issue #1798) when cfg names one, and returns nils when it does not.
// It reads the hash of the sign-in key once, so a missing or bad file stops the start; the handler reads it
// again on each call, so a new key needs no restart. The handler is served as it is, never through a ServeMux:
// it checks the key before it looks at the path. The listener's end is sent to served. backend runs the code
// exchange and DCR; nil makes the listener answer 501 to them.
func serveSignIn(ctx context.Context, cfg config, backend signinroute.Backend, log *slog.Logger, served chan<- error) (*signinroute.Handler, *http.Server, error) {
	if cfg.signInAddr == "" {
		return nil, nil, nil
	}
	if _, err := signinroute.ReadKeyHash(cfg.signInKeyHashFile); err != nil {
		return nil, nil, err
	}
	h, err := signinroute.NewHandler(signinroute.HandlerConfig{
		KeyHash: func() (string, error) { return signinroute.ReadKeyHash(cfg.signInKeyHashFile) },
		Held:    cfg.restoreHold,
		Backend: backend,
		Log:     log,
	})
	if err != nil {
		return nil, nil, err
	}
	ln, err := listen(ctx, cfg.held.signIn, cfg.signInAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("sign-in listener: %w", err)
	}
	srv := &http.Server{
		Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	safego.Go(ctx, log, "signin-listener", func(context.Context) { served <- srv.Serve(ln) })
	log.Info("sign-in listener started", "listen", ln.Addr().String())
	return h, srv, nil
}

// signInGateway is the gateway's side of an MCP sign-in (issue #1799): it reads the flow and the client with the
// gateway's database login, opens client secrets with the loaded keys and seals what it gets to the active gateway
// key (active). Its OAuth requests go through the URL policy of the
// egress routes.
func signInGateway(cfg config, pool *pgxpool.Pool, keys *gatewaykeys.Loader, active *gatewaykeys.PublicKeys, assertion mcpsignin.AssertionKeys,
	log *slog.Logger,
) (*mcpsignin.Gateway, error) {
	tlsCfg, err := mcpsignin.TLSConfig(cfg.signInCAFile)
	if err != nil {
		return nil, fmt.Errorf("--signin-ca-file: %w", err)
	}
	return mcpsignin.NewGateway(mcpsignin.GatewayConfig{
		DB:            pool,
		Keys:          keys.Keyring,
		Recipient:     active,
		AssertionKeys: assertion,
		Policy:        catalog.URLPolicy{Namespace: cfg.namespace, AllowedHosts: cfg.egressAllowedHosts},
		TLS:           tlsCfg,
		Log:           log,
	})
}

// maxLeaseHolder is the longest lease holder name that mcp_sign_ins takes.
const maxLeaseHolder = 253

// leaseHolder names this copy in the refresh lease: the host name, a slash and the boot nonce in hex. The nonce is
// always whole; a long host name is cut to fit the 253 bytes of the column.
func leaseHolder(host string, nonce []byte) string {
	suffix := "/" + hex.EncodeToString(nonce)
	if room := maxLeaseHolder - len(suffix); len(host) > room {
		host = host[:max(room, 0)]
	}
	return host + suffix
}

// signInDelivery gives the token of a server's sign-in on each upstream request of the MCP path, and refreshes it
// under the lease of the row (ADR 0096 A1.5, A1.6; issue #1800). The lease names this copy: the pod name and a
// boot nonce, so a restarted pod does not take the lease of its earlier run for its own. Each refresh is counted by
// its fixed outcome.
func signInDelivery(cfg config, pool *pgxpool.Pool, keys *gatewaykeys.Loader, active *gatewaykeys.PublicKeys, assertion mcpsignin.AssertionKeys,
	reg prometheus.Registerer, log *slog.Logger,
) (*mcpsignin.Delivery, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "koinon-gateway"
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	holder := leaseHolder(host, nonce)
	refreshes := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "koinon_gateway_mcp_sign_in_refreshes_total",
		Help: "Refreshes of MCP sign-in tokens that this copy ran, by outcome (ADR 0096 A1.6).",
	}, []string{"outcome"})
	for _, o := range []string{mcpsignin.RefreshOK, mcpsignin.RefreshInvalidGrant, mcpsignin.RefreshError, mcpsignin.RefreshNotStored, mcpsignin.RefreshClientChanged} {
		refreshes.WithLabelValues(o)
	}
	// Registered once, at the start of the process, as every other metric of koinon-gateway.
	if reg != nil {
		reg.MustRegister(refreshes)
	}
	tlsCfg, err := mcpsignin.TLSConfig(cfg.signInCAFile)
	if err != nil {
		return nil, fmt.Errorf("--signin-ca-file: %w", err)
	}
	return mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
		DB:            pool,
		Keys:          keys.Keyring,
		AssertionKeys: assertion,
		Recipient:     active,
		Policy:        catalog.URLPolicy{Namespace: cfg.namespace, AllowedHosts: cfg.egressAllowedHosts},
		TLS:           tlsCfg,
		Holder:        holder,
		OnRefresh:     func(outcome string) { refreshes.WithLabelValues(outcome).Inc() },
		Log:           log,
	})
}

// loadChecker is the guard's view of its database login (mcpguard.GatewayGuard.Loaded).
type loadChecker interface{ Loaded() error }

// keyReadier is the key loader's readiness (gatewaykeys.Loader.Ready).
type keyReadier interface{ Ready() (bool, error) }

// podReady is the /readyz answer of the pod. A pod is ready when its copy is current (configured, see copyCurrent), its key
// loader holds the keys it needs, and the leak guard reached its database. The guard opens a lazy pool
// and retries every 2 s: a broken login would leave every org target closed behind a ready pod, and a
// rollout would not stop. A nil guard or loader means the pod runs without one. Each later outage is not
// checked here: the guard refuses on its own then (fail closed), and a database blip must not
// remove every endpoint.
func podReady(guard loadChecker, keys keyReadier, configured bool) bool {
	if guard != nil && guard.Loaded() != nil {
		return false
	}
	if keys != nil {
		if ok, _ := keys.Ready(); !ok {
			return false
		}
	}
	return configured
}

// heldRefuse returns next, or, while the install is held (ADR 0107), a handler that refuses every
// request: a held gateway is ready but deny-all, whatever config it holds.
func heldRefuse(held bool, next http.Handler) http.Handler {
	if !held {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, restorehold.Message, http.StatusServiceUnavailable)
	})
}

// copyCurrent is the State part of /readyz (ADR 0132 decision 6, #1610): the copy proved within the last 10 s
// that it applied the newest revision for every half it serves (stateclient.Client.Current, the freshness
// lease). Nothing else decides, so a copy that cannot prove it is not ready: it fails closed, and a copy
// that never applied a revision is not ready either. A held copy (ADR 0107) refuses every call, so it serves
// no revision at all, and its stream may never carry one: it is always current, so a restore-hold rollout is
// not held up by the stream.
func copyCurrent(held bool, current func() error) bool {
	return held || (current != nil && current() == nil)
}

// readyzHandler answers /readyz. ready is asked on every probe and never latches: a pod whose lease ran out
// leaves the Service although it was ready before. Without that, a copy stuck on an old revision would go on
// to accept keys that a later revision revoked (#1347, #1610). A draining pod (term) is not ready.
func readyzHandler(term context.Context, ready func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if term.Err() != nil || !ready() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// serveHealth serves /healthz (the process runs and live, when set, is true) and /readyz (the gateway is ready and
// is not draining) on addr, or on held when it is set. An empty addr serves nothing.
func serveHealth(life, term context.Context, addr string, held net.Listener, ready, live func() bool, log *slog.Logger) error {
	if addr == "" {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if live != nil && !live() {
			http.Error(w, "not live", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", readyzHandler(term, ready))
	ln, err := listen(life, held, addr)
	if err != nil {
		return fmt.Errorf("health listener: %w", err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	safego.Go(life, log, "health-shutdown", func(context.Context) {
		<-life.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(life), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})
	safego.Go(life, log, "health-listener", func(context.Context) {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health listener failed", "addr", addr, "err", err)
		}
	})
	return nil
}

// logAudit writes one structured log line per tool call. It names the agent, target, tool, outcome,
// guard reason, credential kind and, for an upstream failure, the error kind, and never an argument, a result or a token (ADR 0097 decision
// 5). It is written beside the Postgres row (pgaudit) when the gateway has a database login.
type logAudit struct{ log *slog.Logger }

func (a logAudit) Record(ctx context.Context, r mcpgateway.AuditRow) error {
	attrs := []slog.Attr{
		slog.String("audit", "mcp_call"),
		slog.String("org", r.Agent.Org), slog.String("agent", r.Agent.Name),
		slog.String("target", r.Target), slog.String("tool", r.Tool),
		slog.String("outcome", string(r.Outcome)), slog.String("verdict", r.Verdict),
		slog.String("credential", r.CredKind), slog.Duration("duration", r.Duration),
	}
	if r.ErrorKind != "" {
		// Why an upstream call failed: a kind from a fixed set, never the error's text (issue #1840).
		attrs = append(attrs, slog.String("error_kind", string(r.ErrorKind)))
	}
	a.log.LogAttrs(ctx, slog.LevelInfo, "mcp tool call", attrs...)
	return nil
}

// openGuard opens the gateway's database login and builds the leak guard on it, with the Postgres audit
// writer. approve records the approval of a call that needs a person (koinon-api's approval route).
// The guard's route stays closed (every message and call is refused) until the database has answered once; a later outage refuses on its own, because a decision that cannot be recorded is a
// refusal (ADR 0120 section 2).
func openGuard(ctx context.Context, urlFile string, approve mcpguard.ApproveFunc, log *slog.Logger, reg prometheus.Registerer) (*mcpguard.GatewayGuard, mcpgateway.Audit, *pgxpool.Pool, error) {
	dsn, err := readSecretFile(urlFile, "the database URL")
	if err != nil {
		return nil, nil, nil, err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open the guard's database login: %w", errors.New("the connection string does not parse"))
	}
	gm := mcpguard.NewMetrics(reg)
	g := mcpguard.New(pool, mcpguard.Options{
		Logger: log, Metrics: gm,
		// Koinon's own tool servers: the code-host tools and the platform's own tools.
		OwnTargets: append(providers.Default().IDs(), gateway.PlatformTargets()...),
		// A call that needs a person's decision is parked: koinon-api records the ADR 0042 approval of
		// the exact call. If it cannot, the call is refused (fail closed).
		Approve: approve,
	})
	ga := mcpguard.NewGatewayGuard(g, log)
	safego.Go(ctx, log, "guard-load", func(ctx context.Context) {
		for ctx.Err() == nil {
			err := ga.Load(ctx)
			if err == nil {
				log.Info("the leak guard reached its database")
				return
			}
			log.Warn("the leak guard cannot reach its database; org targets stay closed", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	})
	return ga, pgaudit.New(pool), pool, nil
}

// startRecipientKeys starts the work of the gateway's key mount: the key loader, and the passport signing keys,
// which are sealed to the same keys (ADR 0073 P1.1, P1.5).
func startRecipientKeys(ctx context.Context, cfg config, pool *pgxpool.Pool, reg prometheus.Registerer, log *slog.Logger) (*gatewaykeys.Loader, *passportkeys.Keeper, error) {
	keys, err := startKeyLoader(ctx, cfg, pool, reg, log)
	if err != nil {
		return nil, nil, err
	}
	return keys, startPassportKeys(ctx, pool, keys, log), nil
}

// startKeyLoader builds the gateway's key loader on the guard's database login and runs it. The wrapping
// key is the gateway's own; the gateway's identity may decrypt with it and may not encrypt (ADR 0097 12.3).
// The first pass runs in the background: /readyz stays 503 until it passed once.
func startKeyLoader(ctx context.Context, cfg config, pool *pgxpool.Pool, reg prometheus.Registerer, log *slog.Logger) (*gatewaykeys.Loader, error) {
	ws, err := wrapping.New(ctx, cfg.wrapping, wrapping.Service, installid.BoundOnlySource(pool))
	if err != nil {
		return nil, fmt.Errorf("the gateway's key-wrapping key: %w", err)
	}
	copyID, err := stateclient.NewCopyID(cfg.podUID)
	if err != nil {
		return nil, err
	}
	l := gatewaykeys.NewLoader(cfg.recipientKeyDir, pool, ws.WithInstallID(installid.Source(pool)), copyID, gatewaykeys.NewMetrics(reg))
	l.Logf = func(f string, a ...any) { log.Warn(fmt.Sprintf(f, a...)) }
	l.MarkLost = mcpsignin.MarkLost // the sign-in sweep after each load (ADR 0096 A1.7)
	safego.Go(ctx, log, "recipient-keys", l.Run)
	return l, nil
}

// multiAudit writes every row to each Audit. One failing writer does not stop the others, and the
// first error is returned.
type multiAudit []mcpgateway.Audit

func (m multiAudit) Record(ctx context.Context, r mcpgateway.AuditRow) error {
	var first error
	for _, a := range m {
		if err := a.Record(ctx, r); err != nil && first == nil {
			first = err
		}
	}
	return first
}
