package recipes

// Save-request shape shared by create/update: {name, recipe:{...}}
// or {name, text:"<pasted JSON>"}. A non-empty text wins over the
// recipe object (mirroring handleImportRecipe).

import (
	"encoding/json"
	"strings"
)

// SaveRequest is one create/update request body.
type SaveRequest struct {
	Name   *string         `json:"name"`
	Recipe json.RawMessage `json:"recipe"`
	Text   string          `json:"text"`
}

// DecodeSaveRequest parses a save request body; the api layer
// owns the body-size cap and the bad-JSON response.
func DecodeSaveRequest(body []byte) (*SaveRequest, error) {
	var req SaveRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

// RequestedName is the explicit name, or "" when absent.
func (req *SaveRequest) RequestedName() string {
	if req.Name == nil {
		return ""
	}
	return *req.Name
}

// RawRecipe is the recipe payload: pasted text wins over the
// recipe object when non-empty.
func (req *SaveRequest) RawRecipe() []byte {
	if strings.TrimSpace(req.Text) != "" {
		return []byte(req.Text)
	}
	return req.Recipe
}
