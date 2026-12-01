// SPDX-License-Identifier: Apache-2.0

package mcpguard_test

import (
	"context"
	"encoding/json"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stateracloud/koinon/internal/mcpguard"
)

// The specs of this package state a guard check as a request of one method with a target, an agent and
// a tool, and read the answer as pass or refusal. shimServer is that thin shape over mcpguard.Guard. The
// gateway's own adapter (GatewayGuard) is checked in gatewayguard_test.go; this one only lets the specs
// say a call and its result in a few words. It is test code: no production path uses it.

const (
	metaAgent       = "agent"
	metaTool        = "tool"
	methodToolsCall = "tools/call"
)

type authorizationCode int

const permissionDenied authorizationCode = 1

type authorizationError struct {
	Code   authorizationCode
	Reason string
}

func (e *authorizationError) GetReason() string {
	if e == nil {
		return ""
	}
	return e.Reason
}

func (e *authorizationError) GetCode() authorizationCode {
	if e == nil {
		return 0
	}
	return e.Code
}

type mcpRequest struct {
	ServiceNames    []string
	Method          string
	MetadataContext *structpb.Struct
	McpRequest      []byte
}

type mcpResponse struct {
	ServiceNames    []string
	Method          string
	MetadataContext *structpb.Struct
	McpResponse     []byte
}

// mcpRequestResult and mcpResponseResult answer with a refusal (Error) or none (a pass).
type mcpRequestResult struct{ Error *authorizationError }

func (r *mcpRequestResult) GetPass() *struct{} {
	if r.Error == nil {
		return &struct{}{}
	}
	return nil
}
func (r *mcpRequestResult) GetError() *authorizationError { return r.Error }

type mcpResponseResult struct{ Error *authorizationError }

func (r *mcpResponseResult) GetPass() *struct{} {
	if r.Error == nil {
		return &struct{}{}
	}
	return nil
}
func (r *mcpResponseResult) GetError() *authorizationError { return r.Error }

type shimServer struct{ g *mcpguard.Guard }

func newShimServer(g *mcpguard.Guard) *shimServer { return &shimServer{g: g} }

func metaString(s *structpb.Struct, key string) string {
	if s == nil {
		return ""
	}
	return s.GetFields()[key].GetStringValue()
}

func denied(text string) *authorizationError {
	return &authorizationError{Code: permissionDenied, Reason: text}
}

func (s *shimServer) CheckRequest(ctx context.Context, req *mcpRequest) (*mcpRequestResult, error) {
	if req.Method != methodToolsCall {
		return &mcpRequestResult{Error: denied("refused by the leak guard: unexpected method " + req.Method)}, nil
	}
	if len(req.ServiceNames) != 1 {
		return &mcpRequestResult{Error: denied("refused by the leak guard: a tool call must target exactly one server")}, nil
	}
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.McpRequest, &params); err != nil || params.Name == "" {
		return &mcpRequestResult{Error: denied("refused by the leak guard: the tool call's parameters do not parse")}, nil
	}
	out := s.g.Check(ctx, mcpguard.Call{
		Target: req.ServiceNames[0], Agent: metaString(req.MetadataContext, metaAgent),
		Tool: params.Name, Arguments: params.Arguments,
	})
	if out.Verdict.Action == mcpguard.Pass {
		return &mcpRequestResult{}, nil
	}
	return &mcpRequestResult{Error: denied(out.Text)}, nil
}

func (s *shimServer) CheckResponse(ctx context.Context, resp *mcpResponse) (*mcpResponseResult, error) {
	if resp.Method != methodToolsCall {
		if len(resp.ServiceNames) != 1 {
			return &mcpResponseResult{Error: denied("withheld by the leak guard: a reply must come from exactly one server")}, nil
		}
		if err := s.g.CheckUnseen(ctx, metaString(resp.MetadataContext, metaAgent), resp.ServiceNames[0], resp.McpResponse); err != nil {
			text, ok := mcpguard.RefusalText(err)
			if !ok {
				text = "withheld by the leak guard: it could not record this reply (an internal error); try again later"
			}
			return &mcpResponseResult{Error: denied(text)}, nil
		}
		return &mcpResponseResult{}, nil
	}
	if len(resp.ServiceNames) != 1 {
		return &mcpResponseResult{Error: denied("withheld by the leak guard: a tool result must come from exactly one server")}, nil
	}
	tool := metaString(resp.MetadataContext, metaTool)
	if tool == "" {
		return &mcpResponseResult{Error: denied("withheld by the leak guard: the gateway did not name the tool")}, nil
	}
	err := s.g.CheckResult(ctx, mcpguard.Result{
		Target: resp.ServiceNames[0], Agent: metaString(resp.MetadataContext, metaAgent),
		Tool: tool, Result: resp.McpResponse,
	})
	if err != nil {
		text, ok := mcpguard.RefusalText(err)
		if !ok {
			text = "withheld by the leak guard: it could not record this result (an internal error); try again later"
		}
		return &mcpResponseResult{Error: denied(text)}, nil
	}
	return &mcpResponseResult{}, nil
}
