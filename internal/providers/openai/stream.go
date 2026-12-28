package openai

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/providerhttp"
)

func headers(req *http.Request, t AccessTokens) {
	req.Header.Set("Authorization", "Bearer "+t.Access)
	req.Header.Set("ChatGPT-Account-ID", t.AccountID)
	req.Header.Set("originator", "ttc")
	req.Header.Set("User-Agent", "ttc/0.1")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
}

// Give observers their own bytes: mutating a capture must not alter transport
// input or replay state. Callback errors are local, even when typed retryable.
func (a *Adapter) observeBoundary(req llm.Request, attempt int, direction string, payload []byte) error {
	if req.Observe == nil {
		return nil
	}
	return a.observeOwnedBoundary(req, attempt, direction, append(json.RawMessage(nil), payload...))
}

// observeOwnedBoundary transfers ownership of payload to the observer.
func (a *Adapter) observeOwnedBoundary(req llm.Request, attempt int, direction string, payload json.RawMessage) error {
	if req.Observe == nil {
		return nil
	}
	document, err := a.InspectBoundary(direction, payload)
	if err != nil {
		// Inspection is a readable projection, not protocol validation. Preserve
		// malformed native values for raw inspection and let the stream validator
		// retain its normal retry/partial-error semantics. Never expose decoder
		// diagnostics: they may contain fragments of arbitrary upstream data.
		document = llm.InspectionDocument{Sections: []llm.InspectionSection{{
			Title: "Inspection unavailable",
			Fields: []llm.InspectionField{{Name: "reason", Value: llm.InspectionValue{
				Kind: llm.InspectionKindString,
				Text: "Provider payload could not be interpreted; use raw JSON.",
			}}},
		}}}
	}
	err = req.Observe(llm.BoundaryEvent{
		Attempt: attempt, Direction: direction, Payload: payload, Inspection: &document,
	})
	if err != nil {
		return &callbackError{err: err}
	}
	return nil
}

// nativeAttachment retains the occupancy next to the wire part so estimation
// needs neither a second media probe nor a reverse parse of the data URL.
type nativeAttachment struct {
	AudioURL string `json:"audio_url,omitempty"`
	FileData string `json:"file_data,omitempty"`
	Filename string `json:"filename,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Text     string `json:"text,omitempty"`
	Type     string `json:"type"`
	tokens   int
}

// dataURL streams directly into one pre-sized string. EncodeToString followed
// by concatenation can otherwise hold multiple full-size copies of a recording.
func dataURL(payload llm.BinaryPayload) (string, error) {
	var b strings.Builder
	b.Grow(len("data:;base64,") + len(payload.MIMEType) + base64.StdEncoding.EncodedLen(len(payload.Data)))
	b.WriteString("data:")
	b.WriteString(payload.MIMEType)
	b.WriteString(";base64,")
	encoder := base64.NewEncoder(base64.StdEncoding, &b)
	if _, err := encoder.Write(payload.Data); err != nil {
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// binaryPart degrades only unavailable original bytes, not invalid references,
// cancellation or cache failures. Canonical messages remain unchanged.
func binaryPart(ctx context.Context, file llm.BinaryFile, model llm.ModelSpec, textKind string, resolve func(context.Context, llm.BinaryFile) (llm.BinaryPayload, error)) (*nativeAttachment, error) {
	if resolve == nil {
		return nil, errors.New(prompts.OpenAIRequiresBinaryResolver)
	}
	payload, err := resolve(ctx, file)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		var unavailable *llm.UnavailableBinaryFileError
		if errors.As(err, &unavailable) {
			if file.MIMEType != "" {
				if _, err := supportedBinaryType(model, file.MIMEType, file.Bytes); err != nil {
					return nil, err
				}
			} else if !model.Images {
				return nil, errors.New(prompts.OpenAIImagesUnsupported)
			}
			text := unavailable.Error()
			return &nativeAttachment{Type: textKind, Text: text, tokens: textTokens(text)}, nil
		}
		return nil, err
	}
	format, err := supportedBinaryType(model, payload.MIMEType, len(payload.Data))
	if err != nil {
		return nil, err
	}
	file.MIMEType, file.Bytes = payload.MIMEType, len(payload.Data)
	if format.Kind == llm.BinaryKindAudio && (file.DurationMS <= 0 || file.Bytes == 0) {
		return nil, errors.New(prompts.BinaryAudioMetadataRequired)
	}
	url, err := dataURL(payload)
	if err != nil {
		return nil, err
	}
	part := &nativeAttachment{tokens: file.EstimatedTokens()}
	switch format.Kind {
	case llm.BinaryKindImage:
		part.Type, part.ImageURL = "input_image", url
	case llm.BinaryKindAudio:
		part.Type, part.AudioURL = "input_audio", url
	case llm.BinaryKindDocument:
		part.Type, part.FileData = "input_file", url
		part.Filename, err = transportFilename(file, format)
	default:
		return nil, errors.New(prompts.OpenAIInvalidBinaryMetadata)
	}
	return part, err
}

func transportFilename(file llm.BinaryFile, format llm.BinaryFileType) (string, error) {
	name := filepath.Base(file.Path)
	if file.Path == "" || name == "." || name == string(filepath.Separator) {
		return "", errors.New(prompts.OpenAIDocumentFilenameRequired)
	}
	// Content-detected documents may be extensionless or have a misleading
	// suffix. Supply a parser-consistent transport filename without changing
	// the canonical local source path.
	ext := strings.ToLower(filepath.Ext(name))
	matched := false
	for _, candidate := range format.Extensions {
		if ext == "."+strings.ToLower(strings.TrimPrefix(candidate, ".")) {
			matched = true
			break
		}
	}
	if !matched && len(format.Extensions) > 0 {
		name += "." + strings.TrimPrefix(format.Extensions[0], ".")
	}
	return name, nil
}

func supportedBinaryType(model llm.ModelSpec, mt string, size int) (llm.BinaryFileType, error) {
	for _, format := range model.BinaryFileTypes() {
		if format.MIMEType != mt {
			continue
		}
		if !format.Kind.Valid() || format.MaxBytes <= 0 {
			return llm.BinaryFileType{}, errors.New(prompts.OpenAIInvalidBinaryMetadata)
		}
		if size > format.MaxBytes {
			return llm.BinaryFileType{}, fmt.Errorf(prompts.OpenAIBinaryLimit, mt, format.MaxBytes)
		}
		return format, nil
	}
	if strings.HasPrefix(mt, "image/") {
		return llm.BinaryFileType{}, errors.New(prompts.OpenAIImageFormatUnsupported)
	}
	return llm.BinaryFileType{}, fmt.Errorf(prompts.OpenAIBinaryMIMEUnsupported, mt)
}

type nativeTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type nativeReasoning struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}

type nativeRequestHeader struct {
	Model             string           `json:"model"`
	ServiceTier       string           `json:"service_tier"`
	Instructions      string           `json:"instructions"`
	Tools             []nativeTool     `json:"tools"`
	ToolChoice        string           `json:"tool_choice"`
	ParallelToolCalls bool             `json:"parallel_tool_calls"`
	Stream            bool             `json:"stream"`
	Store             bool             `json:"store"`
	PromptCacheKey    string           `json:"prompt_cache_key"`
	Include           []string         `json:"include"`
	Reasoning         *nativeReasoning `json:"reasoning,omitempty"`
}

func requestHeader(req llm.Request) nativeRequestHeader {
	tools := make([]nativeTool, 0, len(req.Tools))
	// Keep supplied schemas in the cache prefix even when tool choice is disabled.
	for _, t := range req.Tools {
		tools = append(tools, nativeTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.Parameters})
	}
	body := nativeRequestHeader{Model: req.Selection.Model.RequestID(), ServiceTier: "default", Instructions: req.System, Tools: tools, ToolChoice: "auto", ParallelToolCalls: true, Stream: true, PromptCacheKey: req.ProviderCacheKey(), Include: []string{"reasoning.encrypted_content"}}
	if req.Selection.Model.ServiceTier != "" {
		body.ServiceTier = req.Selection.Model.ServiceTier
	}
	if req.Selection.Variant != "" && (req.Selection.Variant != "none" || req.Selection.Model.SupportsReasoning) {
		body.Reasoning = &nativeReasoning{Effort: req.Selection.Variant, Summary: "auto"}
	}
	if req.NoTools {
		body.ToolChoice = "none"
	}
	return body
}

// projectInput projects only the supplied canonical suffix, emitting each item
// before proceeding so already encoded binary payloads need not stay in maps.
func projectInput(ctx context.Context, selection llm.Selection, messages []llm.Message, resolve func(context.Context, llm.BinaryFile) (llm.BinaryPayload, error), emit func(map[string]any) error) error {
	for _, m := range llm.ContextFor(selection, messages) {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, file := range m.Files {
			mt := file.MIMEType
			if mt != "" {
				if _, err := supportedBinaryType(selection.Model, mt, file.Bytes); err != nil {
					return err
				}
			} else if !selection.Model.Images {
				return errors.New(prompts.OpenAIImagesUnsupported)
			}
		}
		if m.State != nil {
			if len(m.Files) > 0 {
				return errors.New(prompts.OpenAIReplayBinaryUnsupported)
			}
			if err := m.Validate(); err != nil {
				return fmt.Errorf(prompts.OpenAIProjectModelMessage, err)
			}
			items, err := replayItems(m)
			if err != nil {
				return err
			}
			for _, item := range items {
				if err := emit(item); err != nil {
					return err
				}
			}
			continue
		}
		content, err := m.ModelContent()
		if err != nil {
			return fmt.Errorf(prompts.OpenAIProjectModelMessage, err)
		}
		m.Content = content
		if m.Type == llm.TypeToolResult {
			var output any = m.Content
			if len(m.Files) > 0 {
				parts := []any{map[string]any{"type": "input_text", "text": m.Content}}
				for _, file := range m.Files {
					part, err := binaryPart(ctx, file, selection.Model, "input_text", resolve)
					if err != nil {
						return fmt.Errorf(prompts.OpenAIToolBinaryFile, m.CallID, err)
					}
					parts = append(parts, part)
				}
				output = parts
			}
			if err := emit(map[string]any{"type": "function_call_output", "call_id": m.CallID, "output": output}); err != nil {
				return err
			}
			continue
		}
		if m.Content != "" || len(m.Files) > 0 {
			content := []any{}
			kind := "input_text"
			if m.Type == llm.TypeAssistant {
				kind = "output_text"
			}
			if m.Content != "" {
				content = append(content, map[string]any{"type": kind, "text": m.Content})
			}
			for _, file := range m.Files {
				part, err := binaryPart(ctx, file, selection.Model, kind, resolve)
				if err != nil {
					return fmt.Errorf(prompts.OpenAIMessageBinaryFile, m.Role(), err)
				}
				content = append(content, part)
			}
			message := map[string]any{"type": "message", "role": m.Role(), "content": content}
			if m.Type == llm.TypeAssistant && m.Phase != "" {
				message["phase"] = m.Phase
			}
			if err := emit(message); err != nil {
				return err
			}
		}
		for _, c := range m.Calls {
			if !json.Valid(c.Arguments) {
				return errors.New(prompts.OpenAIInvalidHistoryCallJSON)
			}
			if err := emit(map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": string(c.Arguments)}); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func validateRequestIDs(req llm.Request) error {
	valid := func(id string) bool {
		return id != "" && strings.IndexFunc(id, func(r rune) bool { return r < 33 || r > 126 }) < 0
	}
	if !valid(req.ConversationID) || (req.CacheKey != "" && !valid(req.CacheKey)) {
		return errors.New(prompts.OpenAIConversationIdentityRequired)
	}
	return nil
}

type wireEvent struct {
	Type        string          `json:"type"`
	Delta       string          `json:"delta"`
	Item        json.RawMessage `json:"item"`
	ItemID      string          `json:"item_id"`
	OutputIndex *int            `json:"output_index"`
	Arguments   string          `json:"arguments"`
	Response    struct {
		ID          string     `json:"id"`
		ServiceTier string     `json:"service_tier"`
		Usage       *wireUsage `json:"usage"`
	} `json:"response"`
}

// Stream retries eligible upstream failures within one bounded attempt budget.
// Committed retryable failures return PartialError when another attempt is allowed;
// only the runtime may continue them, with a new request and retained partial history.
// Local validation, callback failures and cancellation never authorize retries.
// Explicit context-length rejection stops immediately without a continuation or
// automatic compaction; already delivered partial output belongs to the caller.
// NoTools replies are buffered until completion, so failed partial text is
// discarded; eligible retries use the same budget without a runtime continuation.
// The subscription endpoint has no verified output cap; OutputTokens reserves context only.
func (a *Adapter) Stream(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
	maxAttempts := req.MaxAttempts
	if maxAttempts < 0 {
		return errors.New(prompts.OpenAIMaxAttemptsNonnegative)
	}
	if maxAttempts == 0 {
		maxAttempts = llm.DefaultMaxAttempts
	}
	if req.PriorAttempts < 0 || req.PriorAttempts >= maxAttempts {
		return errors.New(prompts.OpenAIPriorAttemptsRange)
	}
	if err := validateRequestIDs(req); err != nil {
		return err
	}
	prepared, e := a.preparedInput(ctx, req)
	if e != nil {
		return e
	}
	body := prepared.body
	for attempt := req.PriorAttempts; attempt < maxAttempts; attempt++ {
		tokens, e := a.credentials(ctx)
		if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var transient *llm.TransientError
			if !errors.As(e, &transient) {
				return e
			}
			err := &llm.TransientError{Err: fmt.Errorf(prompts.OpenAIUpstreamAttemptFailed, attempt+1, maxAttempts, e)}
			if attempt == maxAttempts-1 {
				return err
			}
			if e = retryWait(ctx, emit, attempt, maxAttempts, err.Error(), credentialRetryAfter(e)); e != nil {
				return e
			}
			continue
		}
		h, e := http.NewRequestWithContext(ctx, "POST", a.BaseURL+"/responses", body.Reader())
		if e != nil {
			return e
		}
		h.ContentLength = int64(body.Len())
		h.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body.Reader()), nil }
		if (h.URL.Scheme != "http" && h.URL.Scheme != "https") || h.URL.Host == "" {
			return errors.New(prompts.OpenAIEndpointHTTPHostRequired)
		}
		headers(h, tokens)
		// ChatGPT uses session-id for cache affinity; keep it aligned with the body key.
		h.Header.Set("session-id", req.ProviderCacheKey())
		tier := req.Selection.Model.ServiceTier
		if tier == "" {
			tier = "default"
		}
		h.Header.Set("x-codex-routing-hint", "model="+req.Selection.Model.RequestID()+";tier="+tier)
		h.Header.Set("Content-Type", "application/json")
		h.Header.Set("Accept", "text/event-stream")
		for name, values := range h.Header {
			for _, value := range values {
				if !httpguts.ValidHeaderFieldValue(value) {
					return fmt.Errorf(prompts.OpenAIInvalidLocalHeader, name)
				}
			}
		}
		if req.Observe != nil {
			if err := a.observeOwnedBoundary(req, attempt+1, "request", body.CloneBytes()); err != nil {
				return err
			}
		}
		exchange := newResponseExchange(ctx, a.Cancel, a.idleTimeout)
		resp, upstreamErr := a.Client.Do(h.WithContext(exchange.ctx))
		transportFailed := upstreamErr != nil
		outcomeObserved := false
		observeOutcome := func(err error, callbackFailed bool) error {
			if req.Observe == nil || outcomeObserved {
				return nil
			}
			outcomeObserved = true
			status, category, httpStatus := "success", "completed", 0
			if resp != nil {
				httpStatus = resp.StatusCode
			}
			if err != nil {
				status = "failure"
				switch {
				case callbackFailed:
					category = "callback_error"
				case ctx.Err() != nil || errors.Is(err, context.Canceled):
					category = "canceled"
				case transportFailed:
					category = "transport_error"
				case httpStatus != http.StatusOK:
					category = "http_error"
				default:
					category = "response_error"
				}
			}
			payload, _ := json.Marshal(struct {
				Status     string `json:"status"`
				Category   string `json:"category"`
				HTTPStatus int    `json:"http_status,omitempty"`
			}{status, category, httpStatus})
			return a.observeBoundary(req, attempt+1, "outcome", payload)
		}
		if resp != nil && upstreamErr == nil {
			exchange.setBody(resp.Body)
		}
		upstreamErr = exchange.watch.failure(upstreamErr)
		committed, callbackFailed := false, false
		retryAfter := ""
		if upstreamErr != nil {
			exchange.finish(false)
			if err := observeOutcome(upstreamErr, false); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return exchange.withCleanupError(ctx.Err())
			}
			if final := finalSubscriptionFailure(upstreamErr); final != nil {
				return exchange.withCleanupError(final)
			}
			// A response alongside an error means Client.Do rejected a redirect
			// through local policy; retrying that policy cannot recover.
			var idle *idleHTTPError
			if resp != nil && !errors.As(upstreamErr, &idle) {
				return exchange.withCleanupError(errors.New(prompts.OpenAIRedirectPolicyFailed))
			}
			upstreamErr = transportFailure(upstreamErr)
		} else if resp.StatusCode != http.StatusOK {
			retryAfter = resp.Header.Get("Retry-After")
			upstreamErr = httpFailure(tokens.Access, resp)
			upstreamErr = exchange.watch.failure(upstreamErr)
			exchange.finish(false)
		} else {
			retryAfter = resp.Header.Get("Retry-After")
			// Naming and compaction publish only complete no-tools replies.
			// Buffer their text so a failed generation can be retried atomically,
			// rather than requiring a coding continuation or mixing two replies.
			var privateText strings.Builder
			var privateEvents []llm.StreamEvent
			var measured *llm.Usage
			var observeItem func(json.RawMessage) error
			if req.Observe != nil {
				observeItem = func(item json.RawMessage) error {
					err := a.observeBoundary(req, attempt+1, "response", item)
					callbackFailed = callbackFailed || err != nil
					return err
				}
			}
			committed, upstreamErr = parseStreamObserved(tokens.Access, resp.Body, func(event llm.StreamEvent) error {
				if event.Kind == "completed" && event.Usage.Usable() {
					usage := *event.Usage
					measured = &usage
				}
				if req.NoTools && (event.Kind == "call" || event.Kind == "call_start") {
					return errors.New(prompts.OpenAINoToolsReturnedTool)
				}
				if req.NoTools {
					if event.Kind == "text" {
						privateText.WriteString(event.Text)
					} else {
						privateEvents = append(privateEvents, event)
					}
					return nil
				}
				err := emit(event)
				callbackFailed = callbackFailed || err != nil
				return finalCallbackError(err)
			}, exchange.watch, exchange.identify, observeItem)
			if !callbackFailed {
				upstreamErr = exchange.watch.failure(upstreamErr)
			}
			exchange.finish(upstreamErr == nil)
			if !callbackFailed {
				upstreamErr = exchange.watch.failure(upstreamErr)
			}
			if upstreamErr == nil {
				if req.NoTools {
					if privateText.Len() != 0 {
						if err := emit(llm.StreamEvent{Kind: "text", Text: privateText.String()}); err != nil {
							if captureErr := observeOutcome(err, true); captureErr != nil {
								return captureErr
							}
							return finalCallbackError(err)
						}
					}
					for _, event := range privateEvents {
						if err := emit(event); err != nil {
							if captureErr := observeOutcome(err, true); captureErr != nil {
								return captureErr
							}
							return finalCallbackError(err)
						}
					}
				}
				if err := observeOutcome(nil, false); err != nil {
					return err
				}
				if measured != nil {
					a.estimates.remember(prepared.tokens.checkpoint(), measured.InputTokens)
				}
				return nil
			}
			if req.NoTools {
				committed = false // Buffered output has not reached a consumer.
			}
			if !callbackFailed {
				upstreamErr = failureWithRequestID(upstreamErr, redactAccessToken(resp.Header.Get("x-request-id"), tokens.Access))
			}
		}
		if err := observeOutcome(upstreamErr, callbackFailed); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return exchange.withCleanupError(ctx.Err())
		}
		if callbackFailed {
			return exchange.withCleanupError(upstreamErr)
		}
		if final := finalSubscriptionFailure(upstreamErr); final != nil {
			return exchange.withCleanupError(final)
		}
		upstreamErr = exchange.withCleanupError(upstreamErr)
		var capacity *llm.ContextLengthError
		if errors.As(upstreamErr, &capacity) {
			return upstreamErr
		}
		// Other upstream failures share this budget, whether they came from
		// HTTP, SSE, transport or response validation.
		err := &llm.TransientError{Err: fmt.Errorf(prompts.OpenAIUpstreamAttemptFailed, attempt+1, maxAttempts, upstreamErr)}
		if attempt == maxAttempts-1 {
			return err
		}
		if committed {
			return &llm.PartialError{Err: err, Retry: retryMetadata(attempt, maxAttempts, err.Error(), retryDelay(attempt, retryAfter, time.Now()))}
		}
		if e = retryWait(ctx, emit, attempt, maxAttempts, err.Error(), retryAfter); e != nil {
			return e
		}
	}
	return errors.New(prompts.OpenAIAttemptsExhausted)
}

var errStreamLost = errors.New(prompts.OpenAIStreamInterrupted)
var errSubscriptionCertificate = errors.New(prompts.OpenAISubscriptionCertificateFailed)
var errInvalidToolArguments = errors.New(prompts.OpenAICompletedArgumentsNotObject)
var errConflictingToolArguments = errors.New(prompts.OpenAICompletedArgumentsConflict)

// finalSubscriptionFailure preserves final categories without exposing arbitrary
// transport or reader error values. The outer request context may still be live.
func finalSubscriptionFailure(err error) error {
	if errors.Is(err, providerhttp.ErrClosed) {
		return providerhttp.ErrClosed
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, errSubscriptionCertificate) || invalidCertificate(err) {
		return errSubscriptionCertificate
	}
	return nil
}

func parseStream(accessToken string, reader io.Reader, emit func(llm.StreamEvent) error) (bool, error) {
	return parseStreamWithWatch(accessToken, reader, emit, nil, nil)
}

func parseStreamWithWatch(accessToken string, reader io.Reader, emit func(llm.StreamEvent) error, watch *idleHTTPWatch, identify func(string)) (bool, error) {
	return parseStreamObserved(accessToken, reader, emit, watch, identify, nil)
}

func parseStreamObserved(accessToken string, reader io.Reader, emit func(llm.StreamEvent) error, watch *idleHTTPWatch, identify func(string), observeItem func(json.RawMessage) error) (bool, error) {
	scan := bufio.NewScanner(reader)
	scan.Buffer(make([]byte, 4096), 8<<20)
	data := []string{}
	committed, complete := false, false
	calls := map[int]*streamedCall{}
	callIDs := map[string]bool{}
	itemIDs := map[string]bool{}
	nativeItems := map[int]json.RawMessage{}
	retainedBytes := 0
	var streamedText strings.Builder
	eventBytes := 0
	consume := func() error {
		if watch != nil {
			if err := watch.failure(nil); err != nil {
				return err
			}
		}
		if len(data) == 0 {
			return nil
		}
		b := strings.Join(data, "\n")
		data = nil
		eventBytes = 0
		if b == "[DONE]" {
			return nil
		}
		var event wireEvent
		if e := json.Unmarshal([]byte(b), &event); e != nil {
			// Preserve terminal diagnostics even if other response fields have
			// unexpected types; the failure decoder does not consume output.
			var envelope struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(b), &envelope) == nil && (envelope.Type == "error" || envelope.Type == "response.failed" || envelope.Type == "response.incomplete") {
				return streamFailure(accessToken, []byte(b), envelope.Type)
			}
			return errors.New(prompts.OpenAIInvalidStreamJSON)
		}
		var out *llm.StreamEvent
		recognized := true
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			recognized = event.Delta != ""
			retainedBytes += len(event.Delta)
			streamedText.WriteString(event.Delta)
			out = &llm.StreamEvent{Kind: "text", Text: event.Delta}
		case "response.output_item.added":
			var item functionItem
			if err := json.Unmarshal(event.Item, &item); err != nil {
				return errors.New(prompts.OpenAIInvalidAddedItem)
			}
			if item.Type == "function_call" {
				if event.OutputIndex == nil || *event.OutputIndex < 0 || item.ID == "" || item.CallID == "" || item.Name == "" || calls[*event.OutputIndex] != nil || nativeItems[*event.OutputIndex] != nil || callIDs[item.CallID] || itemIDs[item.ID] {
					return errors.New(prompts.OpenAIInvalidToolAnnouncement)
				}
				c := &streamedCall{item: item}
				c.arguments.WriteString(item.Arguments)
				calls[*event.OutputIndex] = c
				callIDs[item.CallID] = true
				itemIDs[item.ID] = true
				retainedBytes += len(item.Arguments) + len(item.ID) + len(item.CallID) + len(item.Name)
				out = &llm.StreamEvent{Kind: "call_start", CallStart: &llm.ToolStart{ID: item.CallID, Name: item.Name}}
			} else {
				recognized = (item.Type == "reasoning" || item.Type == "message") && item.ID != "" && event.OutputIndex != nil && *event.OutputIndex >= 0
			}
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			if event.OutputIndex == nil {
				return errors.New(prompts.OpenAIToolArgumentsMissingIndex)
			}
			c := calls[*event.OutputIndex]
			if c == nil || c.item.ID != event.ItemID || c.finished || c.argumentsDone {
				return errors.New(prompts.OpenAIToolArgumentsInvalidLifecycle)
			}
			if event.Type == "response.function_call_arguments.delta" {
				if c.arguments.Len()+len(event.Delta) > 8<<20 {
					return errors.New(prompts.OpenAIToolArgumentsLimit)
				}
				c.arguments.WriteString(event.Delta)
				c.segments++
				c.streamedBytes += len(event.Delta)
				retainedBytes += len(event.Delta)
				now := time.Now()
				if c.segments == 1 || now.Sub(c.lastProgress) >= 100*time.Millisecond {
					out = c.progressEvent()
					c.lastProgress, c.reportedSegments = now, c.segments
				}
			} else {
				if !validArguments(event.Arguments) {
					return errInvalidToolArguments
				}
				// The finalized argument event is authoritative. Deltas are for live
				// progress and can differ from the completed value.
				c.arguments.Reset()
				c.arguments.WriteString(event.Arguments)
				c.argumentsDone = true
				if c.reportedSegments != c.segments {
					out = c.progressEvent()
					c.reportedSegments = c.segments
				}
			}
		case "response.output_item.done":
			// Capture the actual assembled item, before replay validation or
			// no-tools buffering can reject or discard it.
			if observeItem != nil {
				paused := watch != nil && watch.pause()
				err := observeItem(event.Item)
				if paused {
					watch.resume()
				}
				if err != nil {
					return err
				}
			}
			var item functionItem
			if e := json.Unmarshal(event.Item, &item); e != nil {
				return errors.New(prompts.OpenAIInvalidCompletedItem)
			}
			if item.Type == "function_call" {
				if event.OutputIndex == nil {
					return errors.New(prompts.OpenAICompletedToolMissingIndex)
				}
				c := calls[*event.OutputIndex]
				if c == nil || c.finished || !c.argumentsDone || c.item.ID != item.ID || c.item.CallID != item.CallID || c.item.Name != item.Name {
					return errors.New(prompts.OpenAICompletedToolConflict)
				}
				if c.arguments.String() != item.Arguments {
					return errConflictingToolArguments
				}
				c.finished = true
			} else if item.Type != "reasoning" && item.Type != "message" {
				return errors.New(prompts.OpenAIUnsupportedOutputItem)
			}
			if event.OutputIndex == nil || *event.OutputIndex < 0 || nativeItems[*event.OutputIndex] != nil || item.Type != "function_call" && calls[*event.OutputIndex] != nil {
				return errors.New(prompts.OpenAIInvalidCompletedOutputIndex)
			}
			nativeItems[*event.OutputIndex] = append(json.RawMessage(nil), event.Item...)
			retainedBytes += len(event.Item)
			// Native items stay private until response.completed. In particular,
			// buffered reasoning alone must not prevent a safe transport retry.
		case "response.completed":
			if identify != nil {
				identify(event.Response.ID)
			}
			indices := make([]int, 0, len(calls))
			for _, c := range calls {
				if !c.finished {
					return errors.New(prompts.OpenAIUnfinishedToolArguments)
				}
			}
			for index := range nativeItems {
				indices = append(indices, index)
			}
			sort.Ints(indices)
			reply := llm.Message{Type: llm.TypeAssistant, Content: streamedText.String(), State: &llm.ReplayState{Version: replayVersion}}
			for _, index := range indices {
				reply.State.Items = append(reply.State.Items, nativeItems[index])
				if c := calls[index]; c != nil {
					reply.Calls = append(reply.Calls, llm.ToolCall{ID: c.item.CallID, Name: c.item.Name, Arguments: json.RawMessage(c.arguments.String())})
				}
			}
			if len(indices) > 0 || reply.Content != "" || len(calls) > 0 {
				if _, err := replayItems(reply); err != nil {
					return err
				}
			}
			// The complete model response is now validated. Delivery callbacks
			// may take time, but that is not model inactivity. Keep local abort
			// available for callback/user failures without timing out delivery.
			if watch != nil {
				watch.completeResponse()
				if err := watch.failure(nil); err != nil {
					return err
				}
			}
			for _, index := range indices {
				var native struct {
					Type  string
					Phase string
				}
				if err := json.Unmarshal(nativeItems[index], &native); err != nil {
					return errors.New(prompts.OpenAIInvalidCompletedItemMetadata)
				}
				if native.Type == "message" && native.Phase != "" {
					if err := emit(llm.StreamEvent{Kind: "phase", Phase: native.Phase}); err != nil {
						return err
					}
				}
				if err := emit(llm.StreamEvent{Kind: "state", StateVersion: replayVersion, StateItem: nativeItems[index]}); err != nil {
					return err
				}
			}
			indices = indices[:0]
			for index := range calls {
				indices = append(indices, index)
			}
			sort.Ints(indices)
			for _, index := range indices {
				c := calls[index]
				if err := emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: c.item.CallID, Name: c.item.Name, Arguments: json.RawMessage(c.arguments.String())}}); err != nil {
					return err
				}
			}
			complete = true
			out = &llm.StreamEvent{Kind: "completed", Usage: event.Response.Usage.normalized(), ResponseID: event.Response.ID, ServiceTier: event.Response.ServiceTier}
		case "response.failed", "response.incomplete", "error":
			return streamFailure(accessToken, []byte(b), event.Type)
		default:
			recognized = recognizedModelActivity(event, []byte(b))
			if recognized && identify != nil && (event.Type == "response.created" || event.Type == "response.in_progress") {
				identify(event.Response.ID)
			}
		}
		if retainedBytes > 32<<20 {
			return errors.New(prompts.OpenAIOutputLimit)
		}
		if watch != nil {
			if err := watch.failure(nil); err != nil {
				return err
			}
			if recognized {
				watch.activity()
			}
		}
		if out != nil {
			committed = true
			if e := emit(*out); e != nil {
				return e
			}
		}
		return nil
	}
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			if e := consume(); e != nil {
				return committed, e
			}
			if complete {
				return committed, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			eventBytes += len(line)
			if eventBytes > 8<<20 {
				return committed, errors.New(prompts.OpenAIStreamEventLimit)
			}
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if e := scan.Err(); e != nil {
		if final := finalSubscriptionFailure(e); final != nil {
			return committed, final
		}
		if errors.Is(e, bufio.ErrTooLong) {
			return committed, errors.New(prompts.OpenAIStreamLineLimit)
		}
		var idle *idleHTTPError
		if errors.As(e, &idle) {
			return committed, idle
		}
		return committed, errStreamLost
	}
	if e := consume(); e != nil {
		return committed, e
	}
	if !complete {
		return committed, errStreamLost
	}
	return committed, nil
}

// recognizedModelActivity covers protocol progress that is intentionally not
// published as assistant output. Require the event's identifying payload, not
// merely a recognized type string; arbitrary envelopes cannot keep a response
// alive. Output/tool events are validated by the main parser before activity.
func recognizedModelActivity(event wireEvent, data []byte) bool {
	switch event.Type {
	case "response.created", "response.in_progress":
		return event.Response.ID != ""
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		return event.Delta != "" && event.ItemID != "" && event.OutputIndex != nil && *event.OutputIndex >= 0
	case "response.output_text.done", "response.refusal.done", "response.reasoning_text.done", "response.reasoning_summary_text.done",
		"response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		if event.ItemID == "" || event.OutputIndex == nil || *event.OutputIndex < 0 {
			return false
		}
		var fields struct {
			Text    *string `json:"text"`
			Refusal *string `json:"refusal"`
			Part    *struct {
				Type string `json:"type"`
			} `json:"part"`
		}
		if json.Unmarshal(data, &fields) != nil {
			return false
		}
		switch event.Type {
		case "response.refusal.done":
			return fields.Refusal != nil
		case "response.content_part.added", "response.content_part.done":
			return fields.Part != nil && (fields.Part.Type == "output_text" || fields.Part.Type == "refusal")
		case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
			return fields.Part != nil && fields.Part.Type == "summary_text"
		default:
			return fields.Text != nil
		}
	}
	return false
}

type functionItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type streamedCall struct {
	item                    functionItem
	arguments               strings.Builder
	segments, streamedBytes int
	reportedSegments        int
	lastProgress            time.Time
	argumentsDone, finished bool
}

func (c *streamedCall) progressEvent() *llm.StreamEvent {
	return &llm.StreamEvent{Kind: "call_progress", CallProgress: &llm.ToolProgress{ID: c.item.CallID, Name: c.item.Name, Segments: c.segments, Bytes: c.streamedBytes}}
}

func validArguments(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "{") && json.Valid([]byte(text))
}
