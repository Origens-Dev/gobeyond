package agents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Origens-Dev/go-ai/packages/ai"
)

const (
	maxImageBytes      = 5 << 20
	maxModelImageBytes = 10 << 20
	// The host proxy caps the entire request at 8 MiB. Allow for base64
	// expansion plus the surrounding messages and tool schemas.
	maxHostedModelImageBytes = 5 << 20
	maxImageReferences       = 16
	maxImageRefLength        = 512
)

// ImageResolver opens an image from application-owned storage. The application
// must authorize the opaque handle before opening it. The model runtime closes
// the reader and checks that it contains a bounded PNG or JPEG.
type ImageResolver func(ctx context.Context, reference string) (io.ReadCloser, error)

func (message AIMessage) imageParts(role ai.Role, text string, imageCount *int) ([]ai.Part, error) {
	hasFiles := slices.ContainsFunc(message.Parts, func(part AIMessagePart) bool { return part.Type == "file" })
	if !hasFiles {
		return nil, nil
	}
	if role != ai.RoleUser {
		return nil, errors.New("file parts are supported only in user messages")
	}
	parts := make([]ai.Part, 0, len(message.Parts)+1)
	if text != "" {
		parts = append(parts, ai.TextPart{Text: text})
	}
	for _, part := range message.Parts {
		switch part.Type {
		case "file":
			*imageCount = *imageCount + 1
			if *imageCount > maxImageReferences {
				return nil, errors.New("AI input has too many image attachments")
			}
			if err := validateImageReference(part.Reference, part.MediaType); err != nil {
				return nil, err
			}
			parts = append(parts, ai.FilePart{
				Data:      ai.FileData{Type: ai.FileDataTypeApplicationReference, Reference: part.Reference},
				MediaType: part.MediaType, Filename: part.Filename,
			})
		case "text", "reasoning", "":
			if text == "" && part.Text != "" {
				parts = append(parts, ai.TextPart{Text: part.Text})
			}
		}
	}
	return parts, nil
}

func validateImageReference(reference, mediaType string) error {
	if strings.TrimSpace(reference) == "" || strings.TrimSpace(reference) != reference ||
		len(reference) > maxImageRefLength || strings.Contains(reference, "://") ||
		strings.HasPrefix(reference, "data:") {
		return errors.New("image requires an opaque application reference")
	}
	if mediaType != "image/png" && mediaType != "image/jpeg" {
		return errors.New("image media type must be image/png or image/jpeg")
	}
	return nil
}

func imageMiddleware(resolve ImageResolver, budget int) ai.LanguageModelMiddleware {
	return ai.MiddlewareFunc{
		Generate: func(ctx context.Context, _ ai.LanguageModel, opts ai.LanguageModelCallOptions, next ai.GenerateMiddlewareNext) (*ai.LanguageModelGenerateResult, error) {
			opts, resolved, err := resolveModelImages(ctx, opts, resolve, budget)
			if err != nil {
				return nil, err
			}
			result, err := next(ctx, opts)
			if resolved && result != nil {
				copy := *result
				clearImagePayloads(&copy.Request, &copy.Response)
				result = &copy
			}
			return result, imageModelError(ctx, resolved, err)
		},
		Stream: func(ctx context.Context, _ ai.LanguageModel, opts ai.LanguageModelCallOptions, next ai.StreamMiddlewareNext) (*ai.LanguageModelStreamResult, error) {
			opts, resolved, err := resolveModelImages(ctx, opts, resolve, budget)
			if err != nil {
				return nil, err
			}
			result, err := next(ctx, opts)
			if resolved && result != nil {
				copy := *result
				clearImagePayloads(&copy.Request, &copy.Response)
				if copy.Stream != nil {
					copy.Stream = redactImageStream(ctx, copy.Stream)
				}
				result = &copy
			}
			return result, imageModelError(ctx, resolved, err)
		},
	}
}

func clearImagePayloads(request *ai.RequestMetadata, response *ai.ResponseMetadata) {
	request.Body = nil
	response.Body = nil
	response.Messages = nil
}

func imageModelError(ctx context.Context, resolved bool, err error) error {
	if err == nil || !resolved {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Provider errors can echo request bodies, including inline image bytes.
	return errors.New("model call with image attachments failed")
}

func redactImageStream(ctx context.Context, input <-chan ai.StreamPart) <-chan ai.StreamPart {
	out := make(chan ai.StreamPart)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case part, ok := <-input:
				if !ok {
					return
				}
				clearImagePayloads(&part.Request, &part.Response)
				part.Raw = nil
				part.Err = imageModelError(ctx, true, part.Err)
				select {
				case <-ctx.Done():
					return
				case out <- part:
				}
			}
		}
	}()
	return out
}

func resolveModelImages(ctx context.Context, opts ai.LanguageModelCallOptions, resolve ImageResolver, budget int) (ai.LanguageModelCallOptions, bool, error) {
	var count, total int
	load := func(reference, mediaType string) ([]byte, error) {
		count++
		if count > maxImageReferences {
			return nil, errors.New("model prompt has too many image attachments")
		}
		if err := validateImageReference(reference, mediaType); err != nil {
			return nil, err
		}
		if resolve == nil {
			return nil, errors.New("an application image resolver is required")
		}
		body, err := resolve(ctx, reference)
		if err != nil || body == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("could not open image attachment %d", count)
		}
		defer body.Close()
		limit := min(maxImageBytes, budget-total)
		data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("could not read image attachment %d", count)
		}
		if len(data) > limit {
			return nil, fmt.Errorf("image attachment %d exceeds the model prompt byte limit", count)
		}
		if http.DetectContentType(data) != mediaType {
			return nil, fmt.Errorf("image attachment %d does not match its media type", count)
		}
		total += len(data)
		return data, nil
	}
	var prompt []ai.Message
	for i, message := range opts.Prompt {
		var content []ai.Part
		for j, part := range message.Content {
			resolved, err := resolveImagePart(part, load)
			if err != nil {
				return opts, false, err
			}
			if resolved == nil {
				continue
			}
			if content == nil {
				content = slices.Clone(message.Content)
			}
			content[j] = resolved
		}
		if content != nil {
			if prompt == nil {
				prompt = slices.Clone(opts.Prompt)
			}
			prompt[i].Content = content
		}
	}
	if prompt != nil {
		opts.Prompt = prompt
	}
	return opts, prompt != nil, nil
}

func resolveImagePart(part ai.Part, load func(string, string) ([]byte, error)) (ai.Part, error) {
	switch typed := part.(type) {
	case ai.FilePart:
		if typed.Data.Type == ai.FileDataTypeApplicationReference {
			data, err := load(typed.Data.Reference, typed.MediaType)
			if err != nil {
				return nil, err
			}
			typed.Data = ai.FileData{Type: ai.FileDataTypeBytes, Data: data}
			return typed, nil
		}
	case ai.ToolResultPart:
		var files []ai.ToolResultFile
		for i, file := range typed.Output.Files {
			if file.ApplicationReference == "" {
				continue
			}
			if len(file.Data) != 0 || file.URL != "" {
				return nil, errors.New("tool image reference cannot include inline data or a URL")
			}
			data, err := load(file.ApplicationReference, file.MediaType)
			if err != nil {
				return nil, err
			}
			if files == nil {
				files = slices.Clone(typed.Output.Files)
			}
			files[i].ApplicationReference = ""
			files[i].Data = data
		}
		if files != nil {
			typed.Output.Files = files
			return typed, nil
		}
	}
	return nil, nil
}

// DurableModelTools returns model tools whose image references can cross a
// Temporal activity boundary. Application tool results should contain only
// handles and descriptive data.
func (definition AIDefinition) DurableModelTools() map[string]ai.Tool {
	tools := ModelTools(definition.AI.Tools)
	if definition.AI.ResolveImage == nil {
		return tools
	}
	out := make(map[string]ai.Tool, len(tools))
	for name, tool := range tools {
		if project := tool.ToModelOutput; project != nil {
			tool.ToModelOutput = func(callID string, input, output any) (ai.ToolResultOutput, error) {
				result, err := project(callID, input, output)
				if err != nil {
					return ai.ToolResultOutput{}, err
				}
				for _, file := range result.Files {
					if !strings.HasPrefix(file.MediaType, "image/") && file.ApplicationReference == "" {
						continue
					}
					if len(file.Data) != 0 || file.URL != "" {
						return ai.ToolResultOutput{}, errors.New("durable tool images require an application reference")
					}
					if err := validateImageReference(file.ApplicationReference, file.MediaType); err != nil {
						return ai.ToolResultOutput{}, err
					}
				}
				return result, nil
			}
		}
		out[name] = tool
	}
	return out
}
