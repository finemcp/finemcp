package finemcp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Multi round-trip requests (MRTR, MCP 2026-07-28).
//
// A stateless server cannot send requests to the client mid-call, so a handler
// that needs the user's input (elicitation), an LLM completion (sampling) or
// the client's roots returns [NeedInput]. The server answers the call with an
// input_required result carrying those requests; the client fulfils them and
// retries the same call with the responses and the echoed requestState. The
// handler runs again from the start and reads the responses with
// [InputResponseFor], so it must be safe to re-run: do the side effects only
// once every response is present, or carry progress in the request state.
//
// Over earlier protocol versions the server fulfils the same requests itself
// with server-initiated requests, so one handler serves both.

const (
	// ResultTypeInputRequired marks a result that is not final.
	ResultTypeInputRequired = "input_required"

	maxInputRequests    = 16
	maxInputRounds      = 8
	maxRequestStateSize = 64 << 10
	requestStateTTL     = 10 * time.Minute
)

// InputRequest is one request for the client, embedded in an input_required
// result. Build it with [ElicitInput], [SampleInput] or [RootsInput].
type InputRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// ElicitInput asks the user for input (elicitation/create).
func ElicitInput(p ElicitationParams) InputRequest {
	if p.Mode == "" {
		p.Mode = ElicitModeForm // other SDKs expect the mode on the wire
	}
	return newInputRequest(methodElicitationCreate, p)
}

// SampleInput asks the client's LLM for a completion (sampling/createMessage).
func SampleInput(p CreateMessageParams) InputRequest {
	return newInputRequest(methodSamplingCreateMessage, p)
}

// RootsInput asks the client for its roots (roots/list).
func RootsInput() InputRequest { return InputRequest{Method: methodRootsList} }

func newInputRequest(method string, params any) InputRequest {
	b, err := json.Marshal(params)
	if err != nil {
		// Surfaces as an invalid request when the result is built.
		return InputRequest{Method: method}
	}
	return InputRequest{Method: method, Params: b}
}

// InputRequiredResult is the non-final result of a call that needs client input.
type InputRequiredResult struct {
	ResultType    string                  `json:"resultType"`
	InputRequests map[string]InputRequest `json:"inputRequests,omitempty"`
	RequestState  string                  `json:"requestState,omitempty"`
	Meta          map[string]any          `json:"_meta,omitempty"`
}

// InputRequiredError is returned by a handler (via [NeedInput]) to ask the
// client for input before the call can complete.
type InputRequiredError struct {
	// Requests are keyed by a handler-chosen identifier; the client answers
	// under the same keys.
	Requests map[string]InputRequest
	// State is opaque handler state returned to the handler on the retry via
	// [RequestState]. The server encrypts and authenticates it.
	State []byte
}

func (e *InputRequiredError) Error() string {
	keys := make([]string, 0, len(e.Requests))
	for k := range e.Requests {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Sprintf("input required: %v", keys)
}

// NeedInput makes the current call return input_required with the given
// requests. Return its result from the handler.
func NeedInput(requests map[string]InputRequest) error {
	return &InputRequiredError{Requests: requests}
}

// NeedInputWithState is like [NeedInput] and also keeps state for the retry.
// The state is encrypted, authenticated and expires, but it travels through
// the client: keep it small and re-validate anything security-relevant.
func NeedInputWithState(state []byte, requests map[string]InputRequest) error {
	return &InputRequiredError{Requests: requests, State: state}
}

type ctxKeyInput struct{}

type inputContext struct {
	responses map[string]json.RawMessage
	state     []byte
}

func withInput(ctx context.Context, responses map[string]json.RawMessage, state []byte) context.Context {
	return context.WithValue(ctx, ctxKeyInput{}, &inputContext{responses: responses, state: state})
}

// InputResponses returns the client's responses to the previous
// input_required result, keyed as the handler requested. It is empty on the
// first attempt.
func InputResponses(ctx context.Context) map[string]json.RawMessage {
	if ic, _ := ctx.Value(ctxKeyInput{}).(*inputContext); ic != nil {
		return ic.responses
	}
	return nil
}

// InputResponseFor decodes the client's response for key. The bool reports
// whether the client supplied one.
func InputResponseFor[T any](ctx context.Context, key string) (*T, bool, error) {
	raw, ok := InputResponses(ctx)[key]
	if !ok {
		return nil, false, nil
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, true, fmt.Errorf("input response %q: %w", key, err)
	}
	return &v, true, nil
}

// RequestState returns the state the handler passed to [NeedInputWithState]
// on the previous attempt, or nil on the first.
func RequestState(ctx context.Context) []byte {
	if ic, _ := ctx.Value(ctxKeyInput{}).(*inputContext); ic != nil {
		return ic.state
	}
	return nil
}

// minRequestStateKey is the shortest accepted WithRequestStateKey secret.
const minRequestStateKey = 16

// WithRequestStateKey sets the secret that protects requestState. Servers that
// answer the same client from several instances must share it; by default each
// server uses a random key, so state does not survive a restart. It panics if
// the key is shorter than 16 bytes, since a guessable key would let clients
// forge state.
func WithRequestStateKey(key []byte) ServerOption {
	if len(key) < minRequestStateKey {
		panic(fmt.Sprintf("finemcp: WithRequestStateKey needs at least %d bytes, got %d", minRequestStateKey, len(key)))
	}
	return func(s *Server) {
		sum := sha256.Sum256(key)
		s.stateKey = sum[:]
	}
}

// requestStateEnvelope is the plaintext of a sealed requestState.
type requestStateEnvelope struct {
	Exp  int64  `json:"exp"`
	Data []byte `json:"d,omitempty"`
}

// stateScope binds a requestState to the call it was issued for and to the
// caller, so a token cannot be replayed on another method, target or identity.
func stateScope(ctx context.Context, method, target string) []byte {
	sub := ""
	if ai := AuthInfoFromCtx(ctx); ai != nil {
		sub = ai.Subject
	}
	return []byte(method + "\x00" + target + "\x00" + TenantIDFromCtx(ctx) + "\x00" + sub)
}

func (s *Server) stateAEAD() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.stateKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Server) sealState(scope, data []byte) (string, error) {
	plain, err := json.Marshal(requestStateEnvelope{Exp: time.Now().Add(requestStateTTL).Unix(), Data: data})
	if err != nil {
		return "", err
	}
	aead, err := s.stateAEAD()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, plain, scope)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

var errInvalidRequestState = errors.New("invalid or expired requestState")

func (s *Server) openState(scope []byte, token string) ([]byte, error) {
	if len(token) > maxRequestStateSize*2 {
		return nil, errInvalidRequestState
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, errInvalidRequestState
	}
	aead, err := s.stateAEAD()
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, errInvalidRequestState
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], scope)
	if err != nil {
		return nil, errInvalidRequestState
	}
	var env requestStateEnvelope
	if err := json.Unmarshal(plain, &env); err != nil || time.Now().Unix() > env.Exp {
		return nil, errInvalidRequestState
	}
	return env.Data, nil
}

// inputParams are the retry fields shared by tools/call, prompts/get and
// resources/read.
type inputParams struct {
	InputResponses map[string]json.RawMessage `json:"inputResponses,omitempty"`
	RequestState   string                     `json:"requestState,omitempty"`
}

// withInputFromParams validates the retry fields of a stateless request and
// attaches them to ctx. Requests over earlier protocol versions never carry
// them, so they are ignored there.
func (s *Server) withInputFromParams(ctx context.Context, in inputParams, method, target string) (context.Context, error) {
	if rm := RequestMetaFromCtx(ctx); rm == nil || !isStatelessVersion(rm.ProtocolVersion) {
		return ctx, nil
	}
	if len(in.InputResponses) > maxInputRequests {
		return ctx, errors.New("too many inputResponses")
	}
	var state []byte
	if in.RequestState != "" {
		var err error
		if state, err = s.openState(stateScope(ctx, method, target), in.RequestState); err != nil {
			return ctx, err
		}
	}
	if len(in.InputResponses) == 0 && state == nil {
		return ctx, nil
	}
	return withInput(ctx, in.InputResponses, state), nil
}

// inputRequiredResponse turns a handler's InputRequiredError into the
// input_required response for a stateless request.
func (s *Server) inputRequiredResponse(ctx context.Context, id any, method, target string, ire *InputRequiredError) *JSONRPCResponse {
	if len(ire.Requests) == 0 && len(ire.State) == 0 {
		return NewErrorResponse(id, ErrCodeInternalError, "handler returned input required without requests or state")
	}
	if len(ire.Requests) > maxInputRequests || len(ire.State) > maxRequestStateSize {
		return NewErrorResponse(id, ErrCodeInternalError, "input request too large")
	}
	var caps ClientCaps
	if rm := RequestMetaFromCtx(ctx); rm != nil {
		caps = rm.ClientCapabilities
	}
	for key, r := range ire.Requests {
		if err := checkInputRequest(r, caps); err != nil {
			var missing *missingCapabilityError
			if errors.As(err, &missing) {
				resp := NewErrorResponse(id, ErrCodeMissingRequiredClientCapability,
					fmt.Sprintf("input request %q: %v", key, err))
				resp.Error.Data = map[string]any{"requiredCapabilities": missing.required}
				return resp
			}
			return NewErrorResponse(id, ErrCodeInternalError, fmt.Sprintf("input request %q: %v", key, err))
		}
	}
	res := InputRequiredResult{ResultType: ResultTypeInputRequired, InputRequests: ire.Requests}
	if len(ire.State) > 0 {
		token, err := s.sealState(stateScope(ctx, method, target), ire.State)
		if err != nil {
			return NewErrorResponse(id, ErrCodeInternalError, "could not seal requestState")
		}
		res.RequestState = token
	}
	return NewResponse(id, res)
}

// missingCapabilityError reports that the client did not declare a capability
// an input request needs. required is what the -32021 error's
// data.requiredCapabilities tells the client to declare.
type missingCapabilityError struct {
	what     string
	required ClientCaps
}

func (e *missingCapabilityError) Error() string {
	return "client did not declare the required capability: " + e.what
}

// checkInputRequest validates one request and the client's capability for it.
func checkInputRequest(r InputRequest, caps ClientCaps) error {
	switch r.Method {
	case methodElicitationCreate:
		var p ElicitationParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return fmt.Errorf("invalid elicitation params: %w", err)
		}
		if err := p.validate(); err != nil {
			return err
		}
		if !caps.Elicitation.supportsMode(p.Mode) {
			need := &ElicitationCapability{}
			if p.Mode == ElicitModeURL {
				need.URL = &struct{}{}
			}
			return &missingCapabilityError{"elicitation", ClientCaps{Elicitation: need}}
		}
	case methodSamplingCreateMessage:
		var p CreateMessageParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return fmt.Errorf("invalid sampling params: %w", err)
		}
		if len(p.Messages) == 0 || p.MaxTokens <= 0 {
			return errors.New("sampling needs messages and a positive maxTokens")
		}
		if caps.Sampling == nil {
			return &missingCapabilityError{"sampling", ClientCaps{Sampling: &SamplingCapability{}}}
		}
	case methodRootsList:
		if caps.Roots == nil {
			return &missingCapabilityError{"roots", ClientCaps{Roots: &RootsCapability{}}}
		}
	default:
		return fmt.Errorf("unsupported input request method %q", r.Method)
	}
	return nil
}

// fulfillInputLegacy answers input requests with server-initiated requests, for
// connections that negotiated a protocol version before MRTR.
func (s *Server) fulfillInputLegacy(ctx context.Context, reqs map[string]InputRequest) (map[string]json.RawMessage, error) {
	keys := make([]string, 0, len(reqs))
	for k := range reqs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]json.RawMessage, len(reqs))
	for _, key := range keys {
		r := reqs[key]
		var res any
		var err error
		switch r.Method {
		case methodElicitationCreate:
			var p ElicitationParams
			if err = json.Unmarshal(r.Params, &p); err == nil {
				res, err = s.ElicitUser(ctx, p)
			}
		case methodSamplingCreateMessage:
			var p CreateMessageParams
			if err = json.Unmarshal(r.Params, &p); err == nil {
				res, err = s.CreateMessage(ctx, p)
			}
		case methodRootsList:
			res, err = s.requestClientRoots(ctx)
		default:
			err = fmt.Errorf("unsupported input request method %q", r.Method)
		}
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", key, err)
		}
		if out[key], err = json.Marshal(res); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// requestClientRoots sends roots/list to the client over the connection.
func (s *Server) requestClientRoots(ctx context.Context) (*ListRootsResult, error) {
	sender := RequestSenderFromCtx(ctx)
	if sender == nil {
		return nil, errNoRequestSender
	}
	resp, err := sender(ctx, methodRootsList, struct{}{})
	if err != nil {
		return nil, fmt.Errorf("roots request failed: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("client returned error: %s (code %d)", resp.Error.Message, resp.Error.Code)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}
	var out ListRootsResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode roots result: %w", err)
	}
	return &out, nil
}

// runWithInput runs call, resolving input requests: stateless requests get an
// input_required response, earlier versions are fulfilled in-process and the
// call is retried. The returned response is non-nil only for input_required.
func (s *Server) runWithInput(ctx context.Context, id any, method, target string, call func(context.Context) error) (*JSONRPCResponse, error) {
	stateless := false
	if rm := RequestMetaFromCtx(ctx); rm != nil {
		stateless = isStatelessVersion(rm.ProtocolVersion)
	}
	for round := 0; ; round++ {
		err := call(ctx)
		var ire *InputRequiredError
		if !errors.As(err, &ire) {
			return nil, err
		}
		if stateless {
			return s.inputRequiredResponse(ctx, id, method, target, ire), nil
		}
		if round >= maxInputRounds {
			return nil, errors.New("too many input rounds")
		}
		if len(ire.Requests) > maxInputRequests {
			return nil, errors.New("input request too large")
		}
		responses, ferr := s.fulfillInputLegacy(ctx, ire.Requests)
		if ferr != nil {
			return nil, ferr
		}
		ctx = withInput(ctx, responses, ire.State)
	}
}
