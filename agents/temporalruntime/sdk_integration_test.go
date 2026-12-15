package temporalruntime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/Origens-Dev/go-ai/packages/ai"
	"github.com/Origens-Dev/go-temporal-ai-sdk/activities"
	"github.com/Origens-Dev/go-temporal-ai-sdk/temporalai"
	"github.com/Origens-Dev/go-temporal-ai-sdk/updates"
	"github.com/Origens-Dev/gobeyond/agents"
	"github.com/Origens-Dev/gobeyond/agents/internal/toolsession"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestCompiledRuntimeExecutesModelToolModelAndOwnsTerminal(t *testing.T) {
	model := ai.NewMockLanguageModel("assistant")
	var modelCalls, resolveCalls int
	png := []byte("\x89PNG\r\n\x1a\nimage-attachment-marker")
	model.GenerateFunc = func(_ context.Context, options ai.LanguageModelCallOptions) (*ai.LanguageModelGenerateResult, error) {
		modelCalls++
		if modelCalls == 1 {
			return &ai.LanguageModelGenerateResult{
				Content: []ai.Part{ai.ToolCallPart{
					ToolCallID: "call-1", ToolName: "lookup",
					Input: map[string]any{"orderId": "order-1"},
				}},
				FinishReason: ai.FinishReason{Unified: ai.FinishToolCalls},
			}, nil
		}
		for _, message := range options.Prompt {
			for _, part := range message.Content {
				if tool, ok := part.(ai.ToolResultPart); ok && len(tool.Output.Files) == 1 &&
					bytes.Equal(tool.Output.Files[0].Data, png) && tool.Output.Files[0].ApplicationReference == "" {
					return &ai.LanguageModelGenerateResult{
						Content:      []ai.Part{ai.TextPart{Text: "order-1 is ready"}},
						FinishReason: ai.FinishReason{Unified: ai.FinishStop},
						Request:      ai.RequestMetadata{Body: png},
						Response:     ai.ResponseMetadata{Body: png, Messages: options.Prompt},
					}, nil
				}
			}
		}
		return &ai.LanguageModelGenerateResult{
			Content:      []ai.Part{ai.TextPart{Text: "missing tool image"}},
			FinishReason: ai.FinishReason{Unified: ai.FinishStop},
		}, nil
	}
	provider := ai.NewMockProvider()
	provider.LanguageModels["assistant"] = model
	type lookupInput struct {
		OrderID string `json:"orderId"`
	}
	var toolActor agents.Actor
	var toolSession string
	lookup := agents.DefineTool(agents.ToolConfig{
		Description: "Look up an order",
		ToModelOutput: func(_ string, _, output any) (ai.ToolResultOutput, error) {
			result := output.(map[string]string)
			return ai.ToolResultOutput{Type: "text", Value: result["status"], Files: []ai.ToolResultFile{{
				MediaType: "image/png", ApplicationReference: result["render"],
			}}}, nil
		},
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"orderId": map[string]any{"type": "string"}},
		},
	}, func(ctx context.Context, actor agents.Actor, input lookupInput) (map[string]string, error) {
		toolActor = actor
		toolSession, _ = agents.ToolSessionID(ctx)
		return map[string]string{"orderId": input.OrderID, "status": "ready", "render": "order-render"}, nil
	})
	definition := agents.DefineAI(agents.AIConfig{
		Durable: true, Model: "assistant", Provider: provider,
		ResolveImage: func(_ context.Context, ref string) (io.ReadCloser, error) {
			resolveCalls++
			if ref != "order-render" {
				return nil, errors.New("unexpected render")
			}
			if resolveCalls == 1 {
				return nil, errors.New("temporary storage error")
			}
			return io.NopCloser(bytes.NewReader(png)), nil
		},
		Tools: map[string]ai.Tool{"lookup": lookup}, Revision: "revision-1", MaxSteps: 4,
	})
	runtimes := NewAIRegistry()
	if err := RegisterAI(nil, runtimes, "support", definition); err != nil {
		t.Fatal(err)
	}
	connector := &recordingConnector{}
	acts := activities.New(activities.Options{RuntimeResolver: runtimes, UpdateConnector: connector})

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var referenceAttempts int
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, args converter.EncodedValues) {
		if info.ActivityType.Name != activities.InvokeModelActivity {
			return
		}
		var input activities.InvokeModelArgs
		if err := args.Get(&input); err != nil {
			t.Error(err)
			return
		}
		for _, message := range input.Options.Prompt {
			for _, part := range message.Content {
				for _, file := range part.Output.Files {
					if file.ApplicationReference != "order-render" || len(file.Data) != 0 || file.URL != "" {
						t.Error("durable model activity input contains more than the image reference")
					}
					referenceAttempts++
				}
			}
		}
	})
	env.RegisterWorkflowWithOptions(temporalai.AgentWorkflow, workflow.RegisterOptions{Name: temporalai.AgentWorkflowName})
	env.RegisterActivityWithOptions(acts.InvokeModel, activity.RegisterOptions{Name: activities.InvokeModelActivity})
	env.RegisterActivityWithOptions(acts.InvokeTool, activity.RegisterOptions{Name: activities.InvokeToolActivity})
	env.RegisterActivityWithOptions(acts.WriteRecord, activity.RegisterOptions{Name: activities.WriteRecordActivity})
	env.RegisterActivityWithOptions(acts.EndStream, activity.RegisterOptions{Name: activities.EndStreamActivity})
	env.ExecuteWorkflow(temporalai.AgentWorkflowName, temporalai.AgentInput{
		AgentID: "support", CompiledRevision: "revision-1", ModelID: "assistant",
		Instructions: "Help the customer.", Prompt: "Where is order-1?", MaxSteps: 4,
		Tools:       activities.ToolDefinitionsFromAI(definition.AI.Tools),
		Stream:      updates.Options{StreamID: "run-1", Scope: updates.Scope{AgentID: "support"}},
		ToolContext: toolsession.ExecutionContext(agents.Actor{ID: "user-1", Kind: "user", Metadata: map[string]string{"session_id": "forged"}}, "conversation-1"),
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var result temporalai.AgentResult
	if err := env.GetWorkflowResult(&result); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if resolveCalls != 2 || referenceAttempts != 2 || !bytes.Contains(encoded, []byte("order-render")) ||
		bytes.Contains(encoded, []byte(base64.StdEncoding.EncodeToString(png))) {
		t.Fatalf("durable result should keep only the image reference, resolver attempts = %d, model activity attempts = %d", resolveCalls, referenceAttempts)
	}
	if toolSession != "conversation-1" {
		t.Fatalf("tool session=%q", toolSession)
	}
	if result.Text != "order-1 is ready" || modelCalls != 2 || toolActor.ID != "user-1" {
		t.Fatalf("result/calls/actor = %#v/%d/%#v", result, modelCalls, toolActor)
	}
	connector.mu.Lock()
	defer connector.mu.Unlock()
	if len(connector.records) < 2 {
		t.Fatalf("accepted records = %#v", connector.records)
	}
	if len(connector.terminals) != 1 || connector.terminals[0].Outcome != updates.StreamOutcomeCompleted {
		t.Fatalf("terminal events = %#v", connector.terminals)
	}
}

type recordingConnector struct {
	mu        sync.Mutex
	records   []updates.RecordUpsertEvent
	terminals []updates.StreamEndEvent
}

func (*recordingConnector) BeginPreview(context.Context, updates.PreviewBeginEvent) error { return nil }
func (*recordingConnector) CheckpointPreview(context.Context, updates.PreviewSnapshotEvent) error {
	return nil
}
func (*recordingConnector) EndPreview(context.Context, updates.PreviewEndEvent) error { return nil }
func (connector *recordingConnector) UpsertRecord(_ context.Context, event updates.RecordUpsertEvent) error {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	connector.records = append(connector.records, event)
	return nil
}
func (connector *recordingConnector) EndStream(_ context.Context, event updates.StreamEndEvent) error {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	connector.terminals = append(connector.terminals, event)
	return nil
}
func (*recordingConnector) PublishUpdate(context.Context, updates.UpdateEvent) error { return nil }
