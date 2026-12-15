// SPDX-License-Identifier: Apache-2.0

package mcpservers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/mcptoolpin"
)

// ListedToolFromSDK is the ListedTool of one entry of a tools/list result as the MCP client decoded
// it, with prefix removed from its name. The prober uses it for what a server lists, and the sink
// catalog's hash tool uses it for a recorded list, so both reach the same pin hash (PinOf).
func ListedToolFromSDK(t *mcp.Tool, prefix string) ListedTool {
	lt := ListedTool{Name: strings.TrimPrefix(t.Name, prefix), Description: t.Description}
	if raw, err := json.Marshal(t.InputSchema); err == nil {
		lt.InputSchema = raw
	}
	if t.Annotations != nil {
		lt.ReadOnlyHint = t.Annotations.ReadOnlyHint
		if raw, err := json.Marshal(t.Annotations); err == nil {
			lt.Annotations = raw
		}
	}
	lt.Title = t.Title
	if t.OutputSchema != nil {
		if raw, err := json.Marshal(t.OutputSchema); err == nil {
			lt.OutputSchema = raw
		}
	}
	return lt
}

// PinOf is the tool that SyncTools stores and pins for a listed tool (#1132): every member the model
// sees, sanitised. Its Hash is the tool_hash of the row, which an admin approves and the sink catalog
// reviews. An error (mcptoolpin.ErrUnusable) means the tool cannot be served.
func PinOf(lt ListedTool) (mcptoolpin.Tool, error) {
	pin, _, err := mcptoolpin.Normalise(mcptoolpin.Published{
		Name: lt.Name, Title: lt.Title, Description: lt.Description, Annotations: lt.Annotations,
		InputSchema: publishedSchema(lt), OutputSchema: lt.OutputSchema,
	})
	return pin, err
}

// ToolListOf reads a recorded JSON-RPC tools/list response (a file of sinkcatalog.ToolLists) as
// the prober reads a live one.
func ToolListOf(raw []byte) ([]ListedTool, error) {
	var resp struct {
		Result *mcp.ListToolsResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	if resp.Result == nil || len(resp.Result.Tools) == 0 {
		return nil, errors.New("the file holds no tools/list result")
	}
	out := make([]ListedTool, 0, len(resp.Result.Tools))
	for _, t := range resp.Result.Tools {
		out = append(out, ListedToolFromSDK(t, ""))
	}
	return out, nil
}

// PinHashesOfToolList returns the catalog key (listedCatalogKey, the pin hash) of each tool of a
// recorded tools/list response, by name: the hash the sync stores for the same list. The sink
// catalog's reviewed hashes come from it.
func PinHashesOfToolList(raw []byte) (map[string]string, error) {
	listed, err := ToolListOf(raw)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, lt := range listed {
		key, err := listedCatalogKey(lt)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", lt.Name, err)
		}
		if _, dup := out[lt.Name]; dup {
			return nil, fmt.Errorf("tool %q is listed twice", lt.Name)
		}
		out[lt.Name] = key
	}
	return out, nil
}

// publishedSchema is the input schema as the server published it, or the empty object schema when
// it published none.
func publishedSchema(lt ListedTool) json.RawMessage {
	if len(lt.InputSchema) > 0 {
		return lt.InputSchema
	}
	return json.RawMessage(`{"type":"object"}`)
}
