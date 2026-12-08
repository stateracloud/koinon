// SPDX-License-Identifier: Apache-2.0

package loadtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FakeModel is a running cmd/koinon-fakemodel process with the load scripts.
type FakeModel struct {
	*process
	scripts string
}

// BaseURL is the URL of the fake's routes, for a provider or for the direct run.
func (f *FakeModel) BaseURL() string { return fmt.Sprintf("http://127.0.0.1:%d/v1", f.Port) }

// Stop ends the process and removes its scripts.
func (f *FakeModel) Stop() {
	f.process.Stop()
	_ = os.RemoveAll(f.scripts)
}

// StartFakeModel builds cmd/koinon-fakemodel and starts it on a free port with the load scripts
// ([ModelChat], [ModelStream], [ModelDrain], [ModelSlow]). Stop ends it.
func StartFakeModel(ctx context.Context) (*FakeModel, error) {
	dir, err := os.MkdirTemp("", "koinon-load-scripts-")
	if err != nil {
		return nil, err
	}
	if err := writeModelScripts(dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	p, err := startProcess(ctx, "koinon-fakemodel", func(addr string) []string {
		return []string{"-addr", addr, "-scripts", dir}
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &FakeModel{process: p, scripts: dir}, nil
}

// writeModelScripts writes one script per load model to dir. Every turn reports the same usage, so
// every call costs the same.
func writeModelScripts(dir string) error {
	words := func(n int) string { return strings.TrimSpace(strings.Repeat("word ", n)) }
	usage := fmt.Sprintf("usage: {inputTokens: %d, outputTokens: %d}", CallInputTokens, CallOutputTokens)
	scripts := map[string]string{
		ModelChat:   "turns:\n  - text: ok\n    " + usage + "\n",
		ModelStream: fmt.Sprintf("faults: {eventInterval: %s}\nturns:\n  - text: %s\n    %s\n", StreamInterval, words(StreamEvents-4), usage),
		ModelDrain:  "faults: {eventInterval: 250ms}\nturns:\n  - text: " + words(8) + "\n    " + usage + "\n",
		ModelSlow:   "faults: {delay: 100ms}\nturns:\n  - text: ok\n    " + usage + "\n",
	}
	for model, body := range scripts {
		data := "# SPDX-License-Identifier: Apache-2.0\nmodel: " + model + "\n" + body
		if err := os.WriteFile(filepath.Join(dir, model+".yaml"), []byte(data), 0o600); err != nil {
			return err
		}
	}
	return nil
}
