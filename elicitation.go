package finemcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const methodElicitationCreate = "elicitation/create"

var errElicitationNotSupported = errors.New("client does not support elicitation")

// Elicitation modes and result actions defined by the MCP specification.
const (
	ElicitModeForm = "form"
	ElicitModeURL  = "url"

	ElicitActionAccept  = "accept"
	ElicitActionDecline = "decline"
	ElicitActionCancel  = "cancel"
)

// ElicitationParams is the server's payload for an "elicitation/create" request
// sent to the client. It follows the MCP schema: form mode (the default)
// collects structured input described by RequestedSchema; URL mode sends the
// user to an external URL for sensitive out-of-band interactions.
type ElicitationParams struct {
	// Mode is "form" (default when empty) or "url".
	Mode string `json:"mode,omitempty"`

	// Message is the text shown to the user.
	Message string `json:"message"`

	// RequestedSchema describes the expected response in form mode: a flat JSON
	// Schema object whose properties are primitive types (string, number,
	// integer, boolean, or an enum / array of strings).
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`

	// URL is the page to open in URL mode.
	URL string `json:"url,omitempty"`

	// Meta holds MCP request metadata such as a progress token.
	Meta map[string]any `json:"_meta,omitempty"`
}

// ElicitationResult is the client's response to an "elicitation/create" request.
type ElicitationResult struct {
	// Action is "accept", "decline" or "cancel".
	Action string `json:"action"`

	// Content holds the submitted form values, present only when Action is
	// "accept" in form mode.
	Content map[string]any `json:"content,omitempty"`

	// Meta holds MCP result metadata.
	Meta map[string]any `json:"_meta,omitempty"`
}

// Accepted reports whether the user submitted the form or consented.
func (r *ElicitationResult) Accepted() bool { return r != nil && r.Action == ElicitActionAccept }

// validate checks the params against the schema's rules for the chosen mode.
func (p ElicitationParams) validate() error {
	if p.Message == "" {
		return errors.New("message must not be empty")
	}
	switch p.Mode {
	case "", ElicitModeForm:
		if len(p.RequestedSchema) == 0 {
			return errors.New("requestedSchema is required in form mode")
		}
		// Inspect the encoded form so typed maps (map[string]map[string]string,
		// structs) are accepted like map[string]any.
		raw, err := json.Marshal(p.RequestedSchema)
		if err != nil {
			return fmt.Errorf("requestedSchema is not valid JSON: %w", err)
		}
		var schema struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			return fmt.Errorf("requestedSchema must be an object: %w", err)
		}
		if schema.Type != "object" {
			return errors.New(`requestedSchema must have "type": "object"`)
		}
		if schema.Properties == nil {
			return errors.New("requestedSchema must define properties")
		}
	case ElicitModeURL:
		if p.URL == "" {
			return errors.New("url is required in url mode")
		}
	default:
		return fmt.Errorf("unknown elicitation mode %q", p.Mode)
	}
	return nil
}

// ElicitUser sends an elicitation/create request to the client and blocks
// until the user responds with input.
//
// This is a server-initiated request: the server asks the client to prompt
// the user for input on its behalf. The client must have declared elicitation
// support in its capabilities during initialization.
//
// The context controls the deadline for the entire round-trip.
//
// Prerequisites:
//   - The server must be initialized (initialize handshake completed).
//   - The client must have declared elicitation capability (ClientCaps.Elicitation != nil).
//   - The transport must provide a RequestSender via context.
func (s *Server) ElicitUser(ctx context.Context, params ElicitationParams) (*ElicitationResult, error) {
	var caps *ElicitationCapability
	if rm := RequestMetaFromCtx(ctx); rm != nil && isStatelessVersion(rm.ProtocolVersion) {
		// MCP 2026-07-28: capabilities travel with the request.
		caps = rm.ClientCapabilities.Elicitation
	} else {
		if !s.initialized.Load() {
			return nil, errNotInitializedYet
		}
		s.mu.RLock()
		caps = s.clientCaps.Elicitation
		s.mu.RUnlock()
	}

	if caps == nil {
		return nil, errElicitationNotSupported
	}

	sender := RequestSenderFromCtx(ctx)
	if sender == nil {
		return nil, errNoRequestSender
	}

	// Validate params
	if err := params.validate(); err != nil {
		return nil, err
	}
	if !caps.supportsMode(params.Mode) {
		return nil, fmt.Errorf("%w: mode %q", errElicitationNotSupported, params.Mode)
	}

	resp, err := sender(ctx, methodElicitationCreate, params)
	if err != nil {
		return nil, fmt.Errorf("elicitation request failed: %w", err)
	}

	if resp.Error != nil {
		return nil, fmt.Errorf("client returned error: %s (code %d)", resp.Error.Message, resp.Error.Code)
	}

	// Decode the result
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}

	var result ElicitationResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to decode elicitation result: %w", err)
	}

	return &result, nil
}
