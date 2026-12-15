package agents

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/Origens-Dev/go-ai/packages/ai"
)

func TestAIDefinitionUsesCustomProviderInstructionsAndUIMessages(t *testing.T) {
	model := ai.NewMockLanguageModel("support")
	provider := ai.NewMockProvider()
	provider.LanguageModels["support"] = model
	definition := DefineAI(AIConfig{
		Model: "support", Provider: provider, Instructions: "Be concise.", MaxSteps: 3,
	})
	output, err := definition.Invoke(context.Background(), Actor{ID: "user-1", Kind: "user"}, AIInput{Messages: []AIMessage{
		{Role: "user", Parts: []AIMessagePart{{Type: "text", Text: "hello"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if output.Text != "ok" || output.Model != "support" {
		t.Fatalf("output = %#v", output)
	}
	if len(model.GenerateCalls) != 1 || len(model.GenerateCalls[0].Prompt) != 2 {
		t.Fatalf("model calls = %#v", model.GenerateCalls)
	}
	if got := model.GenerateCalls[0].Prompt[0].Text; got != "Be concise." {
		t.Fatalf("system instructions = %q", got)
	}
}

func TestAIDefinitionValidatesModelAndMessageRole(t *testing.T) {
	actor := Actor{ID: "user-1", Kind: "user"}
	if _, err := DefineAI(AIConfig{}).Invoke(context.Background(), actor, AIInput{Prompt: "hello"}); err == nil {
		t.Fatal("missing model succeeded")
	}
	model := ai.NewMockLanguageModel("support")
	provider := ai.NewMockProvider()
	provider.LanguageModels["support"] = model
	definition := DefineAI(AIConfig{Model: "support", Provider: provider})
	if _, err := definition.Invoke(context.Background(), actor, AIInput{Messages: []AIMessage{{Role: "tool", Content: "unsupported"}}}); err == nil {
		t.Fatal("unsupported wire message role succeeded")
	}
}

func TestAIInputPreservesFileAndTextOrder(t *testing.T) {
	input := AIInput{Messages: []AIMessage{
		{Role: "user", Parts: []AIMessagePart{
			{Type: "text", Text: "check "},
			{Type: "file", MediaType: "image/png", Reference: "render-1"},
			{Type: "text", Text: "alignments"},
		}},
		{Role: "user", Parts: []AIMessagePart{{Type: "file", MediaType: "image/jpeg", Reference: "render-2"}}},
	}}
	msgs, err := input.ToAIMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || len(msgs[0].Content) != 3 || len(msgs[1].Content) != 1 {
		t.Fatalf("messages = %#v", msgs)
	}
	file, ok := msgs[0].Content[1].(ai.FilePart)
	if !ok || file.Data.Type != ai.FileDataTypeApplicationReference || file.Data.Reference != "render-1" {
		t.Fatalf("file = %#v", msgs[0].Content[1])
	}
	input.Messages[0].Parts[1].Reference = "https://example.com/signed-image"
	if _, err := input.ToAIMessages(); err == nil {
		t.Fatal("accepted a URL as an application reference")
	}
}

func TestImageResolverKeepsStreamPayloadsOutOfMetadata(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nimage")
	provider := ai.NewMockProvider()
	model := ai.NewMockLanguageModel("vision")
	model.StreamFunc = func(_ context.Context, opts ai.LanguageModelCallOptions) (*ai.LanguageModelStreamResult, error) {
		file := opts.Prompt[0].Content[0].(ai.FilePart)
		if !bytes.Equal(file.Data.Data, png) || file.Data.Reference != "" {
			t.Fatalf("provider file = %#v", file)
		}
		stream := make(chan ai.StreamPart, 1)
		stream <- ai.StreamPart{Type: "text-delta", TextDelta: "aligned", Raw: opts.Prompt}
		close(stream)
		return &ai.LanguageModelStreamResult{
			Stream: stream, Request: ai.RequestMetadata{Body: opts.Prompt},
		}, nil
	}
	provider.LanguageModels["vision"] = model
	definition := DefineAI(AIConfig{
		Model: "vision", Provider: provider,
		ResolveImage: func(_ context.Context, ref string) (io.ReadCloser, error) {
			if ref != "render-1" {
				t.Fatalf("reference = %q", ref)
			}
			return io.NopCloser(bytes.NewReader(png)), nil
		},
	})
	messages, err := (AIInput{Messages: []AIMessage{
		{Role: "user", Parts: []AIMessagePart{{Type: "file", MediaType: "image/png", Reference: "render-1"}}},
	}}).ToAIMessages()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := definition.LanguageModel()
	if err != nil {
		t.Fatal(err)
	}
	result, err := resolved.DoStream(context.Background(), ai.LanguageModelCallOptions{Prompt: messages})
	if err != nil {
		t.Fatal(err)
	}
	if result.Request.Body != nil || messages[0].Content[0].(ai.FilePart).Data.Reference != "render-1" {
		t.Fatal("image resolution mutated the prompt or exposed its bytes in request metadata")
	}
	if part := <-result.Stream; part.Raw != nil || part.TextDelta != "aligned" {
		t.Fatalf("unexpected stream part: %#v", part)
	}
}
