package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Small-model discipline (P1-03). The model only ever picks
// type + preset/role + a one-sentence goal (+ enum parameters). Its
// output is recovered through three layers, in order:
//
//  1. structured tool_calls (the provider's function-calling shape)
//  2. a bare JSON object in the message body
//  3. a ```json fenced block
//
// Truncated output is rejected outright — never "repaired" by closing
// brackets and guessing the rest. An invalid proposal gets at most
// MaxCorrections correction rounds with the concrete error fed back;
// after that it goes to a human (ErrNeedsHuman).

// MaxCorrections caps model self-correction rounds before human handoff.
const MaxCorrections = 2

// ErrTruncated marks output that ended mid-structure (or with
// finish_reason=length). Callers must not execute anything from it.
var ErrTruncated = errors.New("workflow: model output truncated; refusing to guess the rest")

// ErrNeedsHuman marks proposals that stayed invalid after corrections.
var ErrNeedsHuman = errors.New("workflow: model proposal still invalid after corrections; human required")

// Proposal is the only thing a small model may propose for one node.
type Proposal struct {
	Type   NodeType       `json:"type"`
	Preset string         `json:"preset,omitempty"`
	Role   Role           `json:"role,omitempty"`
	Goal   string         `json:"goal"`
	Params map[string]any `json:"params,omitempty"`
}

// Validate checks the proposal against the closed enums.
func (p Proposal) Validate() error {
	if !p.Type.Valid() {
		return fmt.Errorf("type %q not in {%s}", p.Type, joinTypes())
	}
	if !p.Role.Valid() {
		return fmt.Errorf("role %q is not a registered role", p.Role)
	}
	if p.Type == NodeLLM && p.Role == "" {
		return fmt.Errorf("llm proposal requires a role")
	}
	if strings.TrimSpace(p.Goal) == "" {
		return fmt.Errorf("goal (one sentence) is required")
	}
	if len([]rune(p.Goal)) > MaxGoalRunes {
		return fmt.Errorf("goal exceeds %d runes", MaxGoalRunes)
	}
	// Reuse the node contract for preset validation.
	return ValidateNode(Node{
		ID: "proposal", Type: p.Type, Preset: p.Preset, Role: p.Role, Goal: p.Goal,
	})
}

// ToNode converts a validated proposal into a workflow node.
func (p Proposal) ToNode(id string) Node {
	return Node{
		ID: id, Type: p.Type, Preset: p.Preset, Role: p.Role,
		Goal: p.Goal, Inputs: p.Params,
	}
}

// ModelOutput is one raw model response in any of the three shapes.
type ModelOutput struct {
	// ToolCalls is the structured layer: raw JSON of the tool_calls
	// array (OpenAI shape) if the provider returned one.
	ToolCalls json.RawMessage
	// Content is the message body text.
	Content string
	// FinishReason, when "length", means truncation: reject.
	FinishReason string
}

// ParseProposal recovers a Proposal via the three layers. The layer
// that produced it is returned for observability.
func ParseProposal(out ModelOutput) (Proposal, string, error) {
	if out.FinishReason == "length" {
		return Proposal{}, "", ErrTruncated
	}
	// Layer 1: structured tool_calls.
	if len(out.ToolCalls) > 0 && string(out.ToolCalls) != "null" {
		p, err := parseToolCalls(out.ToolCalls)
		if err == nil {
			return p, "tool_calls", nil
		}
		if errors.Is(err, ErrTruncated) {
			return Proposal{}, "", err
		}
		// Fall through: a malformed tool call may still have a
		// usable body. The validation error is not swallowed if
		// every layer fails (returned below).
		p2, layer, err2 := parseBody(out.Content)
		if err2 == nil {
			return p2, layer, nil
		}
		return Proposal{}, "", err
	}
	return parseBody(out.Content)
}

func parseToolCalls(raw json.RawMessage) (Proposal, error) {
	var calls []struct {
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
		// Some providers inline name/arguments at the top level.
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return Proposal{}, fmt.Errorf("workflow: tool_calls is not an array: %w", err)
	}
	if len(calls) == 0 {
		return Proposal{}, fmt.Errorf("workflow: tool_calls is empty")
	}
	if len(calls) > 1 {
		// No fan-out: one node proposal per turn.
		return Proposal{}, fmt.Errorf("workflow: %d tool calls proposed; exactly one node per turn", len(calls))
	}
	args := calls[0].Function.Arguments
	if len(args) == 0 {
		args = calls[0].Arguments
	}
	if len(args) == 0 {
		return Proposal{}, fmt.Errorf("workflow: tool call has no arguments")
	}
	// Arguments may be a JSON string containing JSON.
	var asString string
	if err := json.Unmarshal(args, &asString); err == nil {
		args = json.RawMessage(asString)
	}
	return decodeProposal(args)
}

func parseBody(content string) (Proposal, string, error) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return Proposal{}, "", fmt.Errorf("workflow: empty model output")
	}
	// Layer 3 first if a fence exists (it is the most explicit), but
	// a bare object is layer 2. Order matters only for reporting.
	if fenced, ok := extractFence(trimmed); ok {
		p, err := decodeProposal([]byte(fenced))
		if err != nil {
			return Proposal{}, "", err
		}
		return p, "fenced_json", nil
	}
	obj, err := extractObject(trimmed)
	if err != nil {
		return Proposal{}, "", err
	}
	p, err := decodeProposal([]byte(obj))
	if err != nil {
		return Proposal{}, "", err
	}
	return p, "body_json", nil
}

func extractFence(s string) (string, bool) {
	start := strings.Index(s, "```")
	if start < 0 {
		return "", false
	}
	rest := s[start+3:]
	// Skip the language tag line.
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	end := strings.Index(rest, "```")
	if end < 0 {
		return "", false // unterminated fence: not usable as layer 3
	}
	return strings.TrimSpace(rest[:end]), true
}

// extractObject returns the first balanced {...} block. Unlike the
// tolerant P0 envelope parser, an unterminated object is ErrTruncated:
// parameters are never hard-completed (截断参数拒绝不硬凑).
func extractObject(s string) (string, error) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", fmt.Errorf("workflow: no JSON object in model output")
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return s[start : i+1], nil
			}
			if depth < 0 {
				return "", fmt.Errorf("workflow: unbalanced JSON in model output")
			}
		}
	}
	return "", ErrTruncated
}

func decodeProposal(raw []byte) (Proposal, error) {
	// A truncated arguments blob fails JSON decoding; surface it as
	// truncation when the structure is visibly unterminated.
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return Proposal{}, fmt.Errorf("workflow: empty proposal")
	}
	if _, err := extractObject(trimmed); errors.Is(err, ErrTruncated) {
		return Proposal{}, ErrTruncated
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var p Proposal
	if err := dec.Decode(&p); err != nil {
		return Proposal{}, fmt.Errorf("workflow: proposal JSON invalid: %w", err)
	}
	if err := p.Validate(); err != nil {
		return Proposal{}, fmt.Errorf("workflow: proposal rejected: %w", err)
	}
	return p, nil
}

// ParseEnvelopeStrict parses a node envelope from model text with the
// same discipline: three layers, truncation rejected, then strict
// envelope validation (no alias guessing).
func ParseEnvelopeStrict(out ModelOutput) (*Envelope, string, error) {
	if out.FinishReason == "length" {
		return nil, "", ErrTruncated
	}
	var raw []byte
	layer := "body_json"
	if fenced, ok := extractFence(strings.TrimSpace(out.Content)); ok {
		raw, layer = []byte(fenced), "fenced_json"
	} else {
		obj, err := extractObject(out.Content)
		if err != nil {
			return nil, "", err
		}
		raw = []byte(obj)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var env Envelope
	if err := dec.Decode(&env); err != nil {
		return nil, "", fmt.Errorf("workflow: envelope JSON invalid: %w", err)
	}
	if env.Artifacts == nil {
		env.Artifacts = []string{}
	}
	if err := ValidateEnvelope(&env); err != nil {
		return nil, "", err
	}
	return &env, layer, nil
}

// GenerateFunc produces one model output. attempt starts at 0;
// correction is empty on the first attempt and otherwise carries the
// concrete validation error to fix.
type GenerateFunc func(ctx context.Context, attempt int, correction string) (ModelOutput, error)

// ProposeWithCorrection drives the correction loop: parse+validate,
// feed the error back at most MaxCorrections times, then hand to a
// human. Truncation is not correctable by re-asking with the same
// budget silently — it counts as a failed attempt like any other, so
// a model that keeps truncating reaches a human quickly.
func ProposeWithCorrection(ctx context.Context, gen GenerateFunc) (Proposal, int, error) {
	correction := ""
	var lastErr error
	for attempt := 0; attempt <= MaxCorrections; attempt++ {
		out, err := gen(ctx, attempt, correction)
		if err != nil {
			return Proposal{}, attempt, err
		}
		p, _, err := ParseProposal(out)
		if err == nil {
			return p, attempt, nil
		}
		lastErr = err
		correction = "Your previous output was rejected: " + err.Error() +
			". Reply with exactly one JSON object {\"type\":...,\"preset\":...,\"role\":...,\"goal\":\"one sentence\"} using only registered enum values."
	}
	return Proposal{}, MaxCorrections, fmt.Errorf("%w: %v", ErrNeedsHuman, lastErr)
}
