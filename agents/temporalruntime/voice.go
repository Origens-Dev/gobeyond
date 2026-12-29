package temporalruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Origens-Dev/go-ai/packages/ai"
	"github.com/Origens-Dev/gobeyond/agents"
	"github.com/Origens-Dev/gobeyond/agents/voice"
	"google.golang.org/genai"
)

const (
	// DefaultGeminiLiveOpeningTurn asks the model to speak first without waiting
	// on caller VAD. Connected-agent preparation suppresses this at Start and
	// kicks it when caller media activates instead.
	DefaultGeminiLiveOpeningTurn = "Please greet the caller briefly now."
	// DefaultGeminiLiveModel is the Gemini Developer API Live audio model.
	DefaultGeminiLiveModel = "gemini-live-1"
	// Vertex-oriented Live id; Gemini Developer API rejects this for bidiGenerateContent.
	defaultLiveModelFallbackVertex = "gemini-live-2.5-flash-native-audio"
	// Verified on generativelanguage.googleapis.com v1alpha (2026-09-02).
	defaultLiveModelFallbackGoogle = "gemini-2.5-flash-native-audio-preview-12-2025"
	pcmMIMEType                    = "audio/pcm;rate=16000"
)

// liveSession is the narrow genai Live session surface used by the adapter so
// unit tests can inject a fake without dialing Google.
type liveSession interface {
	SendRealtimeInput(input genai.LiveRealtimeInput) error
	SendClientContent(input genai.LiveClientContentInput) error
	SendToolResponse(input genai.LiveToolResponseInput) error
	Receive() (*genai.LiveServerMessage, error)
	Close() error
}

type liveDialer func(ctx context.Context, definition agents.AIDefinition, model string, config *genai.LiveConnectConfig) (liveSession, error)

// GeminiLiveAdapter implements voice.Adapter with google.golang.org/genai Live.
type GeminiLiveAdapter struct {
	definition agents.AIDefinition
	dial       liveDialer
}

// NewGeminiLiveAdapter returns the production Live adapter for definition.
func NewGeminiLiveAdapter(definition agents.AIDefinition) *GeminiLiveAdapter {
	return &GeminiLiveAdapter{definition: definition, dial: dialGenaiLive}
}

// ErrGeminiProviderEvidenceUnsupported means the supported genai Live client
// cannot supply the original received frame and metric-presence evidence required
// by voice.ProviderEvent. Legacy OnUsage remains available, without that proof.
var ErrGeminiProviderEvidenceUnsupported = errors.New("gemini live provider evidence is unsupported by the configured SDK")

// Start opens a Live session and returns a handle that pumps PCM and tools.
func (adapter *GeminiLiveAdapter) Start(ctx context.Context, cfg voice.StartConfig, pcmIn <-chan []byte, pcmOut chan<- voice.AudioFrame) (voice.SessionHandle, voice.StartResult, error) {
	if adapter == nil {
		return nil, voice.StartResult{}, errors.New("gemini live adapter is required")
	}
	// Reject before any provider connection or opening turn: a required durable
	// evidence callback must never be silently ignored while incurring usage.
	if cfg.OnProviderEvent != nil {
		return nil, voice.StartResult{}, ErrGeminiProviderEvidenceUnsupported
	}
	if err := cfg.Actor.Validate(); err != nil {
		return nil, voice.StartResult{}, err
	}
	voice.NormalizeSampleRates(&cfg)
	cfg.Instructions = agents.ResolveInstructions(cfg.Instructions, cfg.Metadata)
	if strings.TrimSpace(cfg.Instructions) == "" {
		cfg.Instructions = agents.ResolveInstructions(adapter.definition.AI.Instructions, cfg.Metadata)
	}
	cfg.VoiceName = agents.ResolveVoiceName(cfg.VoiceName, cfg.Metadata)
	if strings.TrimSpace(cfg.VoiceName) == "" {
		cfg.VoiceName = agents.ResolveVoiceName(adapter.definition.AI.VoiceName, cfg.Metadata)
	}

	model := strings.TrimSpace(adapter.definition.AI.LiveModel)
	if override := strings.TrimSpace(cfg.VoiceModel); override != "" {
		model = override
	}
	if model == "" {
		return nil, voice.StartResult{}, errors.New("AI agent LiveModel is required for voice")
	}
	definition := adapter.definition
	if model == DefaultGeminiLiveModel {
		inference := strings.TrimSpace(definition.AI.Inference)
		if inference != "" && !strings.EqualFold(inference, "google") {
			return nil, voice.StartResult{}, errors.New("gemini-live-1 requires google inference")
		}
		definition.AI.Inference = "google"
	}
	selectedTools, err := controlTools(definition, cfg)
	if err != nil {
		return nil, voice.StartResult{}, err
	}
	cfg = selectedControlConfig(cfg, selectedTools)
	selectedDefinition := definition
	selectedDefinition.AI.Tools = selectedTools
	// CallControl selections already include verified dial tools (and remote
	// reads). Do not re-filter VoiceControl/VoiceRemoteRead metadata or Gemini
	// never sees dial_contact / search_operator_directory.
	var liveTools []*genai.Tool
	if cfg.CallControl != nil {
		liveTools = liveToolsFromSelected(selectedTools)
	} else {
		liveTools = liveToolsFromDefinition(selectedDefinition, nil)
	}
	connectCfg := &genai.LiveConnectConfig{
		ResponseModalities: []genai.Modality{genai.ModalityAudio},
		Tools:              liveTools,
	}
	if len(liveTools) > 0 {
		names := liveToolNames(liveTools)
		log.Printf("gemini live tools declared count=%d names=%s", len(names), strings.Join(names, ","))
	}
	// Gemini Developer API rejects system_instruction parts with an empty
	// oneof (close 1007). Omit the field when instructions resolve empty.
	if instr := strings.TrimSpace(cfg.Instructions); instr != "" {
		connectCfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: instr}},
		}
	}
	if voiceName := strings.TrimSpace(cfg.VoiceName); voiceName != "" {
		connectCfg.SpeechConfig = &genai.SpeechConfig{
			VoiceConfig: &genai.VoiceConfig{
				PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{VoiceName: voiceName},
			},
		}
	}
	dial := adapter.dial
	if dial == nil {
		dial = dialGenaiLive
	}
	connectedModel := model
	session, err := dial(ctx, definition, model, connectCfg)
	if err != nil {
		fallback := strings.TrimSpace(os.Getenv("GOBEYOND_LIVE_MODEL_FALLBACK"))
		if fallback == "" {
			if strings.EqualFold(strings.TrimSpace(definition.AI.Inference), "google") {
				fallback = defaultLiveModelFallbackGoogle
			} else {
				fallback = defaultLiveModelFallbackVertex
			}
		}
		// A Live 1 request must never silently downgrade to another model.
		if !cfg.RequireExactVoiceModel && model != DefaultGeminiLiveModel && fallback != model {
			session, err = dial(ctx, definition, fallback, connectCfg)
			if err == nil {
				connectedModel = fallback
			}
		}
		if err != nil {
			return nil, voice.StartResult{}, fmt.Errorf("gemini live connect: %w", err)
		}
	}
	if err := sendGeminiLiveOpeningAtStart(session); err != nil {
		_ = session.Close()
		return nil, voice.StartResult{}, err
	}
	clientTools := clientToolsFromDefinition(selectedDefinition, nil)
	if cfg.CallControl != nil {
		// Remote-read tools keep Execute handlers; declare them for dispatch
		// even though VoiceRemoteRead would be stripped by the ordinary filter.
		clientTools = clientToolsFromSelected(selectedTools)
	}
	return &geminiLiveHandle{
			control: liveControlGate{maxTurns: controlTurnLimit(cfg)},
			cfg:     cfg,
			session: session,
			// Native Google Search is a server-side Live tool. Only authored
			// function tools are dispatched back to the host.
			tools:   clientTools,
			model:   connectedModel,
			backend: liveUsageBackend(definition.AI.Inference),
			pcmIn:   pcmIn,
			pcmOut:  pcmOut,
		}, voice.StartResult{
			InputFormat:  voice.AudioFormat{Encoding: voice.EncodingPCM16LE, SampleRate: voice.DefaultPCMInSampleRate, Channels: 1},
			OutputFormat: voice.AudioFormat{Encoding: voice.EncodingPCM16LE, SampleRate: voice.DefaultPCMOutSampleRate, Channels: 1},
		}, nil
}

type geminiLiveHandle struct {
	control liveControlGate
	cfg     voice.StartConfig
	session liveSession
	tools   map[string]ai.Tool
	model   string
	backend string
	pcmIn   <-chan []byte
	pcmOut  chan<- voice.AudioFrame

	closeOnce  sync.Once
	closed     chan struct{}
	usageSeq   atomic.Uint64
	barrierSeq atomic.Uint64
	writeMu    sync.Mutex
	toolWG     sync.WaitGroup
	toolErrCh  chan error
}

func (h *geminiLiveHandle) ConnectedModel() string {
	return h.model
}

func (handle *geminiLiveHandle) Run(ctx context.Context) error {
	if handle == nil || handle.session == nil {
		return errors.New("gemini live session is not started")
	}
	if handle.closed == nil {
		handle.closed = make(chan struct{})
	}
	ctx, cancel := context.WithCancel(ctx)
	var pumpWG sync.WaitGroup
	defer func() {
		cancel()
		// Receive has no context argument. Close the socket before joining its
		// reader, including when the uplink fails or the owner cancels.
		_ = handle.Close()
		pumpWG.Wait()
		handle.toolWG.Wait()
	}()
	handle.toolErrCh = make(chan error, 1)

	sendErrCh := make(chan error, 1)
	recvErrCh := make(chan error, 1)
	pumpWG.Add(2)
	go func() { defer pumpWG.Done(); sendErrCh <- handle.sendPCM(ctx) }()
	go func() { defer pumpWG.Done(); recvErrCh <- handle.receiveLoop(ctx) }()

	select {
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	case err := <-recvErrCh:
		cancel()
		_ = handle.Close()
		<-sendErrCh
		handle.toolWG.Wait()
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			return err
		}
		select {
		case toolErr := <-handle.toolErrCh:
			return toolErr
		default:
		}
		return nil
	case err := <-sendErrCh:
		if err != nil {
			cancel()
			_ = handle.Close()
			<-recvErrCh
			handle.toolWG.Wait()
			if !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		}
		// pcmIn closed: keep receiving model audio/tool calls until cancel or EOF.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErrCh:
			cancel()
			_ = handle.Close()
			handle.toolWG.Wait()
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				return err
			}
			return nil
		}
	}
}

func (handle *geminiLiveHandle) Close() error {
	var err error
	handle.closeOnce.Do(func() {
		if handle.closed != nil {
			close(handle.closed)
		}
		if handle.session != nil {
			err = handle.session.Close()
		}
	})
	return err
}

func (handle *geminiLiveHandle) sendPCM(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-handle.closed:
			return nil
		case chunk, ok := <-handle.pcmIn:
			if !ok {
				return nil
			}
			if len(chunk) == 0 {
				continue
			}
			if err := handle.sendRealtimeInput(genai.LiveRealtimeInput{
				Audio: &genai.Blob{Data: chunk, MIMEType: pcmMIMEType},
			}); err != nil {
				return err
			}
		}
	}
}

func (handle *geminiLiveHandle) receiveLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-handle.closed:
			return nil
		default:
		}
		message, err := handle.session.Receive()
		if err != nil {
			if handle.control.stopped() {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if handle.control.stopped() {
			return nil
		}
		if message == nil {
			continue
		}
		handle.reportUsage(message.UsageMetadata)
		if message.ServerContent != nil && message.ServerContent.Interrupted {
			if err := handle.control.emit(ctx, handle.pcmOut, voice.AudioFrame{Interrupted: true}); err != nil {
				return err
			}
			// Interruption wins over co-present model content. Do not allow
			// stale audio from the interrupted turn into the playout queue.
			continue
		}
		if message.ToolCall != nil {
			if err := handle.dispatchToolCall(ctx, message.ToolCall); err != nil {
				return err
			}
			continue
		}
		if message.ServerContent != nil && message.ServerContent.ModelTurn != nil {
			var embedded []*genai.FunctionCall
			for _, part := range message.ServerContent.ModelTurn.Parts {
				if part == nil {
					continue
				}
				if part.FunctionCall != nil {
					embedded = append(embedded, part.FunctionCall)
					continue
				}
				if part.InlineData == nil || len(part.InlineData.Data) == 0 {
					continue
				}
				if err := handle.control.emit(ctx, handle.pcmOut, voice.AudioFrame{Data: append([]byte(nil), part.InlineData.Data...)}); err != nil {
					return err
				}
			}
			if len(embedded) > 0 {
				if err := handle.dispatchToolCall(ctx, &genai.LiveServerToolCall{FunctionCalls: embedded}); err != nil {
					return err
				}
			}
		}
		// GenerationComplete means the provider stopped generating. It is not
		// the semantic end of a turn when a tool continuation is pending.
		if message.ServerContent != nil && message.ServerContent.TurnComplete {
			if reason := strings.TrimSpace(string(message.ServerContent.TurnCompleteReason)); reason != "" {
				log.Printf("gemini live turn_complete_reason=%s", reason)
			}
			if err := handle.control.emit(ctx, handle.pcmOut, voice.AudioFrame{TurnComplete: true}); err != nil {
				return err
			}
		}
	}
}

// liveToolBatchAllRemoteReads reports whether every tool in the batch is a
// Maglev VoiceRemoteRead (directory search / platform read). Used only to skip
// playout barriers and classify timeout errors — not to set a Live budget.
// Native Live tools (e.g. Google search) are not VoiceRemoteRead.
func liveToolBatchAllRemoteReads(handle *geminiLiveHandle, call *genai.LiveServerToolCall) bool {
	if handle == nil || call == nil || len(call.FunctionCalls) == 0 {
		return false
	}
	for _, functionCall := range call.FunctionCalls {
		if functionCall == nil {
			return false
		}
		name := strings.TrimSpace(functionCall.Name)
		tool, ok := handle.lookupTool(name)
		if !ok {
			return false
		}
		if _, read := agents.VoiceRemoteReadPolicy(tool); !read {
			return false
		}
	}
	return true
}

func liveFunctionArgFields(call *genai.LiveServerToolCall) []string {
	if call == nil {
		return nil
	}
	fields := make([]string, 0, len(call.FunctionCalls))
	for _, c := range call.FunctionCalls {
		if c == nil {
			fields = append(fields, "-")
			continue
		}
		if len(c.Args) == 0 {
			fields = append(fields, "empty")
			continue
		}
		keys := make([]string, 0, len(c.Args))
		for key := range c.Args {
			key = strings.TrimSpace(key)
			if key != "" {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			fields = append(fields, "empty")
			continue
		}
		fields = append(fields, strings.Join(keys, "+"))
	}
	return fields
}

func liveToolNames(tools []*genai.Tool) []string {
	var names []string
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl == nil {
				continue
			}
			name := strings.TrimSpace(decl.Name)
			if name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

func (handle *geminiLiveHandle) dispatchToolCall(ctx context.Context, call *genai.LiveServerToolCall) error {
	if call == nil || len(call.FunctionCalls) == 0 {
		return nil
	}
	names := make([]string, 0, len(call.FunctionCalls))
	for _, c := range call.FunctionCalls {
		if c == nil {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = "(unnamed)"
		}
		names = append(names, name)
	}
	log.Printf("gemini live function_call names=%s arg_fields=%s", strings.Join(names, ","), strings.Join(liveFunctionArgFields(call), ","))
	if handle.cfg.CallControl != nil {
		if len(call.FunctionCalls) == 1 && call.FunctionCalls[0] != nil &&
			callControlAllows(handle.cfg, strings.TrimSpace(call.FunctionCalls[0].Name)) {
			return handle.dispatchControl(ctx, call)
		}
		// Directory/search reads share the CallControl session but execute via
		// ordinary tool handlers, not the verified dial executor.
	}
	handle.toolWG.Add(1)
	go func() {
		defer handle.toolWG.Done()
		// Live outer timeout is only a backstop. Temporal LocalActivity owns the
		// directory-read budget; Maglev host HTTP is next. This must stay longer
		// than Temporal + host so it never fires first in normal operation.
		remoteReads := liveToolBatchAllRemoteReads(handle, call)
		callCtx, cancel := context.WithTimeout(ctx, liveToolBackstopBudget)
		defer cancel()
		responses := make([]*genai.FunctionResponse, len(call.FunctionCalls))
		var wg sync.WaitGroup
		for i, functionCall := range call.FunctionCalls {
			if functionCall == nil {
				continue
			}
			wg.Add(1)
			go func(i int, functionCall *genai.FunctionCall) {
				defer wg.Done()
				name := strings.TrimSpace(functionCall.Name)
				tool, ok := handle.lookupTool(name)
				if !ok || tool.Execute == nil {
					log.Printf("gemini live tool missing name=%s registered=%d", name, len(handle.tools))
					responses[i] = &genai.FunctionResponse{ID: functionCall.ID, Name: name,
						Response: map[string]any{"error": fmt.Sprintf("unknown tool %q", name)}}
					return
				}
				call := ai.ToolCall{ToolCallID: functionCall.ID, ToolName: name, Input: functionCall.Args}
				result, err := executeVoiceAgentTool(callCtx, tool, call, liveVoiceToolOptions(handle.cfg, tool, call))
				response := map[string]any{"result": result}
				if err != nil {
					log.Printf("gemini live tool execute name=%s err=%v", name, err)
					response = map[string]any{"error": liveToolErrorMessage(err, remoteReads)}
				}
				responses[i] = &genai.FunctionResponse{ID: functionCall.ID, Name: name, Response: response}
			}(i, functionCall)
		}
		wg.Wait()
		responses = compactFunctionResponses(responses)
		if len(responses) == 0 {
			return
		}
		// Deliver FunctionResponse even when callCtx expired. Silent return on
		// expiry leaves Gemini waiting forever. Hardens a real response-drop
		// path; not proven as the Oct 8 softphone smoke root cause.
		timedOut := callCtx.Err() != nil
		// Remote-read tools (directory search) are not announcement barriers.
		if !timedOut && handle.cfg.OnPlayoutBarrier != nil && !remoteReads {
			if sessionCanceled(handle.waitPlayoutBarrier(callCtx, strings.Join(names, ","))) {
				return
			}
		}
		if err := handle.sendToolResponse(genai.LiveToolResponseInput{FunctionResponses: responses}); err != nil {
			handle.reportAsyncError(err)
		}
	}()
	return nil
}

// Timeout layer ordering for Maglev directory reads (see TestVoiceRemoteReadTimeoutLayerOrdering):
//
//	voiceRemoteReadActivityTimeout (Temporal LocalActivity)
//	  < hostVoiceReadControlPostTimeout (Maglev controlPost, ~10s)
//	  < liveToolBackstopBudget (Live adapter only; must not fire first)
//
// Mailbox playback keeps its own longer LocalActivity StartToClose (30s).
const (
	voiceRemoteReadActivityTimeout  = 8 * time.Second
	voicePlaybackActivityTimeout    = 30 * time.Second
	hostVoiceReadControlPostTimeout = 10 * time.Second // Maglev host_voice_control read path
	liveToolBackstopBudget          = 45 * time.Second
)

func liveToolErrorMessage(err error, remoteRead bool) string {
	if err == nil {
		return "tool could not be completed"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if remoteRead {
			return "directory search timed out"
		}
		return "tool timed out"
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "tool could not be completed"
	}
	return msg
}

func compactFunctionResponses(in []*genai.FunctionResponse) []*genai.FunctionResponse {
	out := make([]*genai.FunctionResponse, 0, len(in))
	for _, response := range in {
		if response != nil {
			out = append(out, response)
		}
	}
	return out
}

func (handle *geminiLiveHandle) sendRealtimeInput(input genai.LiveRealtimeInput) error {
	handle.writeMu.Lock()
	defer handle.writeMu.Unlock()
	return handle.control.write(func() error { return handle.session.SendRealtimeInput(input) })
}

func (handle *geminiLiveHandle) sendToolResponse(input genai.LiveToolResponseInput) error {
	handle.writeMu.Lock()
	defer handle.writeMu.Unlock()
	return handle.control.write(func() error { return handle.session.SendToolResponse(input) })
}

func (handle *geminiLiveHandle) reportAsyncError(err error) {
	if err == nil || handle.toolErrCh == nil || errors.Is(err, context.Canceled) {
		return
	}
	select {
	case handle.toolErrCh <- err:
	default:
	}
}

func (handle *geminiLiveHandle) lookupTool(name string) (ai.Tool, bool) {
	if tool, ok := handle.tools[name]; ok {
		return tool, true
	}
	for key, tool := range handle.tools {
		if strings.TrimSpace(tool.Name) == name || key == name {
			return tool, true
		}
	}
	return ai.Tool{}, false
}

func (handle *geminiLiveHandle) reportUsage(meta *genai.UsageMetadata) {
	if handle == nil || handle.cfg.OnUsage == nil || meta == nil {
		return
	}
	prompt := int64(meta.PromptTokenCount) + int64(meta.ToolUsePromptTokenCount)
	completion := int64(meta.ResponseTokenCount) + int64(meta.ThoughtsTokenCount)
	total := int64(meta.TotalTokenCount)
	if prompt == 0 && completion == 0 && total == 0 {
		return
	}
	if prompt == 0 && completion == 0 && total > 0 {
		prompt = total
	}
	handle.usageSeq.Add(1)
	handle.cfg.OnUsage(voice.Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
		Model:            handle.model,
		Backend:          handle.backend,
	})
}

func liveUsageBackend(inference string) string {
	switch strings.ToLower(strings.TrimSpace(inference)) {
	case "google":
		return "google"
	default:
		return "vertex"
	}
}

func liveToolsFromDefinition(definition agents.AIDefinition, enabled []string) []*genai.Tool {
	return liveToolsFromSelected(voiceToolsFromDefinition(definition, enabled))
}

func liveToolsFromSelected(tools map[string]ai.Tool) []*genai.Tool {
	if len(tools) == 0 {
		return nil
	}
	declarations := make([]*genai.FunctionDeclaration, 0, len(tools))
	nativeGoogleSearch := false
	for key, tool := range agents.ModelTools(tools) {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			name = key
		}
		if isWebSearchTool(name) {
			nativeGoogleSearch = true
			continue
		}
		decl := &genai.FunctionDeclaration{
			Name: name, Description: tool.Description,
		}
		// Gemini Live ignores ParametersJsonSchema (empty args / undeclared
		// usable tools). Use typed Parameters and flatten oneOf/anyOf.
		if tool.InputSchema != nil {
			decl.Parameters = liveParametersSchema(tool.InputSchema)
		}
		declarations = append(declarations, decl)
	}
	if !nativeGoogleSearch && len(declarations) == 0 {
		return nil
	}
	result := make([]*genai.Tool, 0, 2)
	if nativeGoogleSearch {
		result = append(result, &genai.Tool{GoogleSearch: &genai.GoogleSearch{}})
	}
	if len(declarations) > 0 {
		result = append(result, &genai.Tool{FunctionDeclarations: declarations})
	}
	return result
}

func clientToolsFromSelected(tools map[string]ai.Tool) map[string]ai.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make(map[string]ai.Tool, len(tools))
	for key, tool := range agents.ModelTools(tools) {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			name = key
		}
		if isWebSearchTool(name) || tool.Execute == nil {
			continue
		}
		out[key] = tool
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func callControlAllows(cfg voice.StartConfig, name string) bool {
	if cfg.CallControl == nil || name == "" {
		return false
	}
	for _, allowed := range cfg.CallControl.ToolNames {
		if allowed == name {
			return true
		}
	}
	return false
}

// clientToolsFromDefinition returns authored callback tools for Gemini's
// client-side dispatcher. Native web search is a server tool and must not be
// registered as a callback.
func clientToolsFromDefinition(definition agents.AIDefinition, enabled []string) map[string]ai.Tool {
	tools := voiceToolsFromDefinition(definition, enabled)
	if len(tools) == 0 {
		return nil
	}
	out := make(map[string]ai.Tool, len(tools))
	for key, tool := range agents.ModelTools(tools) {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			name = key
		}
		if isWebSearchTool(name) {
			continue
		}
		out[key] = tool
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func voiceToolsFromDefinition(definition agents.AIDefinition, enabled []string) map[string]ai.Tool {
	if len(definition.AI.Tools) == 0 {
		return nil
	}
	out := make(map[string]ai.Tool)
	for key, tool := range definition.AI.Tools {
		if agents.VoicePlaybackCompletionPolicy(tool) {
			continue
		}
		if _, playback := agents.VoicePlaybackPolicyFor(tool); playback {
			continue
		}
		if _, read := agents.VoiceRemoteReadPolicy(tool); read {
			continue
		}
		if _, controlled := agents.VoiceControlPolicy(tool); controlled {
			continue
		}
		if agents.VoiceWritePolicy(tool) {
			continue
		}
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			name = key
		}
		if agents.VoiceToolEnabled(enabled, key, name) {
			out[key] = tool
		}
	}
	return out
}

func dialGenaiLive(ctx context.Context, definition agents.AIDefinition, model string, config *genai.LiveConnectConfig) (liveSession, error) {
	clientCfg, err := genaiClientConfig(definition.AI.Inference)
	if err != nil {
		return nil, err
	}
	client, err := genai.NewClient(ctx, clientCfg)
	if err != nil {
		return nil, err
	}
	session, err := client.Live.Connect(ctx, model, config)
	if err != nil {
		return nil, err
	}
	return session, nil
}

func genaiClientConfig(inference string) (*genai.ClientConfig, error) {
	switch strings.ToLower(strings.TrimSpace(inference)) {
	case "vertex", "":
		// Hosted Live dogfood defaults to Vertex + ADC. Empty Inference still
		// selects Vertex so catalog text agents that add LiveModel without
		// restating Inference keep the secure hosted path.
		project := strings.TrimSpace(firstEnv("GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT"))
		location := strings.TrimSpace(firstEnv("GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"))
		if project == "" || location == "" {
			return nil, errors.New("vertex Live requires GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_LOCATION (or GOOGLE_CLOUD_REGION)")
		}
		return &genai.ClientConfig{
			Backend:     genai.BackendVertexAI,
			Project:     project,
			Location:    location,
			HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta1"},
		}, nil
	case "google":
		apiKey := strings.TrimSpace(firstEnv("GOOGLE_API_KEY", "GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY"))
		if apiKey == "" {
			return nil, errors.New("google Live requires GOOGLE_API_KEY, GEMINI_API_KEY, or GOOGLE_GENERATIVE_AI_API_KEY")
		}
		return &genai.ClientConfig{
			Backend:     genai.BackendGeminiAPI,
			APIKey:      apiKey,
			HTTPOptions: genai.HTTPOptions{APIVersion: "v1alpha"},
		}, nil
	default:
		return nil, fmt.Errorf("Live Inference %q is not supported; use vertex or google", inference)
	}
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func (h *geminiLiveHandle) dispatchControl(ctx context.Context, call *genai.LiveServerToolCall) error {
	if len(call.FunctionCalls) != 1 || call.FunctionCalls[0] == nil {
		return errors.New("one control call per turn required")
	}
	h.toolWG.Add(1)
	go func() {
		defer h.toolWG.Done()
		h.control.serial.Lock()
		defer h.control.serial.Unlock()
		c := call.FunctionCalls[0]
		if !h.control.begin() {
			log.Printf("gemini live control begin rejected name=%s (turn budget or terminal)", strings.TrimSpace(c.Name))
			return
		}
		result, terminal, err := invokeControl(ctx, h.cfg, ai.ToolCall{ToolCallID: c.ID, ToolName: c.Name, Input: c.Args}, h.barrierSeq.Add(1))
		if terminal {
			h.control.finish(true)
			_ = h.Close()
			return
		}
		response := map[string]any{"result": result}
		if err != nil {
			response = map[string]any{"error": "call could not be completed"}
		}
		sendErr := h.sendToolResponse(genai.LiveToolResponseInput{FunctionResponses: []*genai.FunctionResponse{{ID: c.ID, Name: c.Name, Response: response}}})
		h.control.finish(false)
		if sendErr != nil {
			h.reportAsyncError(sendErr)
		}
	}()
	return nil
}

// liveOpeningTurnText returns the configured opening kick text, or empty when
// suppressed. An unset env uses DefaultGeminiLiveOpeningTurn.
func liveOpeningTurnText() string {
	opening := strings.TrimSpace(os.Getenv("GOBEYOND_LIVE_OPENING_TURN"))
	if opening == "-" {
		return ""
	}
	if opening == "" {
		return DefaultGeminiLiveOpeningTurn
	}
	return opening
}

func sendGeminiLiveOpeningTurn(session liveSession, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || session == nil {
		return nil
	}
	if err := session.SendRealtimeInput(genai.LiveRealtimeInput{Text: text}); err != nil {
		return fmt.Errorf("gemini live opening turn: %w", err)
	}
	return nil
}

func sendGeminiLiveOpeningAtStart(session liveSession) error {
	return sendGeminiLiveOpeningTurn(session, liveOpeningTurnText())
}

// KickGeminiLiveOpeningOnAttach sends the default opening realtime turn on an
// already-connected Gemini Live session after caller media commits. Connected-
// agent preparation sets GOBEYOND_LIVE_OPENING_TURN=- at Start; this restores
// proactive greeting without waiting on caller speech.
func KickGeminiLiveOpeningOnAttach(handle voice.SessionHandle) error {
	h, ok := handle.(*geminiLiveHandle)
	if !ok || h.session == nil {
		return fmt.Errorf("kick gemini live opening: invalid handle")
	}
	return sendGeminiLiveOpeningTurn(h.session, DefaultGeminiLiveOpeningTurn)
}
