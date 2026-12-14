// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// usageRecords keeps the usage records that koinon-api receives.
type usageRecords struct {
	mu   sync.Mutex
	recs []gateway.UsageRecord
}

func (u *usageRecords) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagewire.LogsPath || r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		var req collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		recs, _, _ := usagewire.Decode(&req)
		u.mu.Lock()
		u.recs = append(u.recs, recs...)
		u.mu.Unlock()
	})
}

func (u *usageRecords) byModel() map[string]gateway.UsageRecord {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]gateway.UsageRecord{}
	for _, r := range u.recs {
		out[r.Model] = r
	}
	return out
}

// #1835: the drain of the model path is at least the maximum stream length, and a call ends at the bound. So a
// rollout never cuts a model stream: a stream shorter than the bound finishes and is charged its real usage, and a
// longer one ends at the bound with a clear error, before the drain ends.
var _ = Describe("koinon-gateway, model path drain", func() {
	It("lets a stream in flight at SIGTERM finish, and ends a stream at the bound with an error event", func(ctx SpecContext) {
		const (
			bound = 3 * time.Second
			text  = "one two three four five six seven eight"
		)
		// "short" streams for about 1.5 s; "long" would stream for about 6 s, past the bound.
		up, err := fakemodel.New(
			fakemodel.Script{
				Model: "short", Faults: fakemodel.Faults{EventInterval: 150 * time.Millisecond},
				Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8}}},
			},
			fakemodel.Script{
				Model: "long", Faults: fakemodel.Faults{EventInterval: 600 * time.Millisecond},
				Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8}}},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		fake := httptest.NewServer(up)
		DeferCleanup(fake.Close)

		agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}
		price := &gateway.Price{Input: "3", Output: "15"}
		st := gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: "acme", Name: "fake", Type: "custom", BaseURL: fake.URL + "/v1", Models: []gateway.Model{
					{Name: "short", Format: modelformat.OpenAI, Price: price},
					{Name: "long", Format: modelformat.OpenAI, Price: price},
				},
			}}},
		}
		u := staterev.Snapshot(st)
		u.Revision = 1
		usage := &usageRecords{}
		apiURL := stateAPI(&memStore{cur: u}, usage.handler()).URL

		cfg := loadConfig(apiURL, writeToken())
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies = true, false, 1
		cfg.maxStream, cfg.drain, cfg.shutdownDelay = bound, bound, 200*time.Millisecond
		term, done := startReplica(cfg)

		// stream starts one stream and sends its whole body, once read, on the channel. The first event is read
		// before stream returns, so the call is in flight.
		stream := func(model string) <-chan string {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+cfg.listenAddr+"/v1/chat/completions",
				strings.NewReader(`{"model":"`+model+`","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+fakeKey)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			br := bufio.NewReader(resp.Body)
			first, err := br.ReadString('\n')
			Expect(err).NotTo(HaveOccurred())
			out := make(chan string, 1)
			go func() {
				defer GinkgoRecover()
				defer func() { _ = resp.Body.Close() }()
				rest, err := io.ReadAll(br)
				Expect(err).NotTo(HaveOccurred(), "%s: the stream ends cleanly, not with a cut connection", model)
				out <- first + string(rest)
			}()
			return out
		}
		short, long := stream("short"), stream("long")
		term() // SIGTERM while both streams are in flight

		var body string
		Eventually(short, racescale.D(10*time.Second)).Should(Receive(&body))
		Expect(body).To(ContainSubstring("eight"), "the short stream finishes")
		Expect(body).To(ContainSubstring("[DONE]"))
		Eventually(long, racescale.D(10*time.Second)).Should(Receive(&body))
		Expect(body).NotTo(ContainSubstring("eight"))
		Expect(body).To(ContainSubstring(modelgateway.MaxStreamType), "the long stream ends at the bound with a clear error")

		Eventually(done, racescale.D(15*time.Second)).Should(Receive(BeNil()), "the gateway drains and stops")
		recs := usage.byModel()
		Expect(recs).To(HaveKey("short"))
		Expect(recs["short"].Error).To(BeEmpty(), "the stream that finished in the drain has no error")
		Expect(recs["short"].OutputTokens).To(Equal(int64(8)), "and is charged its real usage")
		Expect(recs).To(HaveKey("long"))
		Expect(recs["long"].Error).To(Equal("MaxStream"))
	}, SpecTimeout(time.Minute))
})
