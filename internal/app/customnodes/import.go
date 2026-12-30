package customnodes

// Import shape dispatch (migration M4): the api handler only
// reads the request body (multipart/raw zip bytes, or the plain
// JSON body) and hands the bytes here; which shape it is, the
// per-shape limits, provenance and the imported/pending counts
// are decided in this package, exactly as the handler did.

import (
	"encoding/json"
	"time"

	"lever/internal/app/upload"
	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/customnode"
)

// Type aliases so the api layer names custom-node types through
// the application layer only (no direct workflow/customnode edge).
type (
	Definition      = customnode.Definition
	ValidationError = customnode.ValidationError
)

// Domain errors re-exported for the api error mapping.
var (
	ErrNotFound = customnode.ErrNotFound
	ErrConflict = customnode.ErrConflict
)

// Actor is the provenance recorded for create/update: agent
// requests register as pending review, the owner's own
// definitions are approval-free. Decided by the caller from the
// authenticated request, never claimed by the definition.
func Actor(isAgent bool) string {
	if isAgent {
		return "agent"
	}
	return "user"
}

// ImportSource is the provenance recorded for imported
// definitions (always pending one owner review).
func ImportSource(isAgent bool) string {
	if isAgent {
		return "agent"
	}
	return "import"
}

// DecodeDefinition extracts one definition from a request body:
// the bare definition or a {"custom_node": {...}} / {"node": {...}}
// wrapper, mirroring recipe import tolerance. Server-owned fields
// (version, hash, approved_hash, timestamps) are never taken from
// the caller — a caller cannot self-approve.
func DecodeDefinition(body []byte) (*Definition, error) {
	var wrapper struct {
		CustomNode json.RawMessage `json:"custom_node"`
		Node       json.RawMessage `json:"node"`
	}
	raw := body
	if json.Unmarshal(body, &wrapper) == nil {
		if len(wrapper.CustomNode) > 0 {
			raw = wrapper.CustomNode
		} else if len(wrapper.Node) > 0 {
			raw = wrapper.Node
		}
	}
	var def Definition
	if err := json.Unmarshal(raw, &def); err != nil {
		return nil, err
	}
	def.Version = 0
	def.Hash = ""
	def.ApprovedHash = ""
	def.CreatedAt = time.Time{}
	def.UpdatedAt = time.Time{}
	return &def, nil
}

// ImportError is an import dispatch failure carrying the exact
// error code and message the handler always returned (HTTP 400).
type ImportError struct {
	Code string
	Msg  string
}

func (e *ImportError) Error() string { return e.Msg }

// ImportOutcome is one import call's per-item results plus the
// imported/pending_review counts the response reports.
type ImportOutcome struct {
	Results  []ImportResult
	Imported int
	Pending  int
}

func summarize(results []ImportResult) *ImportOutcome {
	out := &ImportOutcome{Results: results}
	for _, res := range results {
		switch res.Status {
		case "pending_review":
			out.Imported++
			out.Pending++
		case "existing_pending":
			out.Pending++
		}
	}
	return out
}

// ImportPayload dispatches one import body. zipShape means the
// bytes arrived as multipart file or raw application/zip (already
// size-normalized by the api upload reader): a PK zip imports as
// a package, anything else is a single JSON file. Otherwise the
// body is plain JSON: a {zip_base64} envelope imports as a
// package, anything else is definition JSON (bundle/array/single,
// at most 100 per call).
func (s *Service) ImportPayload(raw []byte, source string, zipShape bool) (*ImportOutcome, *ImportError) {
	if zipShape {
		if len(raw) >= 2 && raw[0] == 'P' && raw[1] == 'K' {
			results, err := s.ImportZip(raw, source)
			if err != nil {
				return nil, &ImportError{Code: errcode.CustomNodeZipInvalid, Msg: err.Error()}
			}
			return summarize(results), nil
		}
		// Single JSON file uploaded as multipart.
		defs, err := ParseJSON(raw)
		if err != nil {
			return nil, &ImportError{Code: errcode.BadJSON, Msg: "文件不是合法的自定义节点 JSON：" + err.Error()}
		}
		return summarize(s.ImportDefinitions(defs, source, "")), nil
	}
	if upload.HasBase64(raw) {
		zipRaw, _, uerr := upload.DecodeEnvelope(raw)
		if uerr != nil {
			return nil, &ImportError{Code: uerr.Code, Msg: uerr.Msg}
		}
		results, err := s.ImportZip(zipRaw, source)
		if err != nil {
			return nil, &ImportError{Code: errcode.CustomNodeZipInvalid, Msg: err.Error()}
		}
		return summarize(results), nil
	}
	defs, err := ParseJSON(raw)
	if err != nil {
		return nil, &ImportError{Code: errcode.BadJSON, Msg: "请求体不是合法的自定义节点 JSON：" + err.Error()}
	}
	if len(defs) > 100 {
		return nil, &ImportError{Code: errcode.CustomNodeTooMany, Msg: "一次最多导入 100 个自定义节点"}
	}
	return summarize(s.ImportDefinitions(defs, source, "")), nil
}
