# Agents

Agents live under `agents/`, sibling to `app/` and `workflows/`. Each immediate
child is one isolated Go package with an exported compiler-visible definition:

```text
agents/<id>/agent.go
```

An agent can be a typed application handler or a framework-owned AI loop.
Typed handlers remain useful for deterministic and custom runtimes:

```go
package support

import (
  "context"
  gbagents "github.com/Origens-Dev/gobeyond/agents"
)

type Input struct { Message string `json:"message"` }
type Output struct { Message string `json:"message"` }

func Run(_ context.Context, actor gbagents.Actor, input Input) (Output, error) {
  return Output{Message: actor.ID + ": " + input.Message}, nil
}

var Agent = gbagents.Define(gbagents.Config{}, Run, gbagents.Slots{
  Channels: []gbagents.Channel{{ID: "web"}},
})
```

The zero-value config is direct: the handler runs in the site process for the
lowest latency. Set `Durable: true` to compile the same typed handler into a
Temporal workflow plus activity. `TaskQueue` is a logical queue name; an empty
durable queue resolves to `default`. Direct agents do not create Temporal
pollers.

```go
var Agent = gbagents.Define(gbagents.Config{
  Durable: true,
  TaskQueue: "support",
}, Run)
```

## AI agents

`DefineAI` hides provider construction, prompt conversion, streaming, the tool
loop, and Temporal model/tool activities. Its folder adds the always-on system
prompt as Markdown:

```text
agents/support/
├── agent.go
├── instructions.md
└── tools.go       # optional; ordinary files in the same Go package
```

```go
package support

import (
  "context"
  gbagents "github.com/Origens-Dev/gobeyond/agents"
)

type LookupInput struct { OrderID string `json:"orderId"` }
type LookupOutput struct { Status string `json:"status"` }

var lookupOrder = gbagents.DefineTool(
  gbagents.ToolConfig{
    Description: "Look up an order visible to the current customer.",
    // Optional. Empty inherits the owning durable agent's queue.
    TaskQueue: "order-lookups",
    InputSchema: map[string]any{
      "type": "object",
      "properties": map[string]any{"orderId": map[string]any{"type": "string"}},
      "required": []string{"orderId"},
    },
  },
  func(ctx context.Context, actor gbagents.Actor, input LookupInput) (LookupOutput, error) {
    return lookupForActor(ctx, actor.ID, input.OrderID)
  },
)

var Agent = gbagents.DefineAI(gbagents.AIConfig{
  Model: "openai/gpt-4o-mini",
  Tools: map[string]gbagents.AITool{"lookup-order": lookupOrder},
})
```

Hosted agents should author OpenRouter catalog ids, not an `origens/` prefix
and not a first-segment `openrouter/` bypass:

```go
var Agent = gbagents.DefineAI(gbagents.AIConfig{
  Model: "google/gemini-2.5-flash",
})
```

`openai/gpt-4o-mini`, `google/gemini-2.5-flash`, and `x-ai/grok-4.6` are catalog
ids. On a hosted worker they resolve through the slot-private host-report
socket (`POST /v1/ai-proxy`). Do not add `openai`, `google`, `x-ai`, or `grok`
as built-in first-segment providers.

`AIConfig.Inference` is a process-local unmetered bypass for customer BYOK. The
compiler allowlists `openrouter`, `google`, `vertex`, `anthropic`, and `bedrock`
(`grok` is not available until go-ai owns xai). Inference is not copied into
`.gobeyond/agents.json`, `dist/deploy/agents.json`, or Temporal workflow input.
A missing customer key fails closed and does not fall through to the gateway.
Dogfood default agents must omit Inference so hosted traffic stays metered.

For a Gemini Developer API key created in Google AI Studio, keep the normal
catalog model id and opt into the direct Google provider:

```go
var Agent = gbagents.DefineAI(gbagents.AIConfig{
  Model:     "google/gemini-2.5-flash",
  Inference: "google",
})
```

Set `GOOGLE_GENERATIVE_AI_API_KEY` in the site or worker runtime. GoBeyond
removes the `google/` catalog prefix before calling the Gemini Developer API.
This API-key path is distinct from the Vertex path (`Inference: "vertex"`),
which retains Vertex AI project/location authentication. Omitting `Inference`
keeps `google/...` on GoBeyond's hosted, metered model gateway.

A first-segment `openrouter/...`, `anthropic/...`, `bedrock/...`, or
`vertex/...` model still selects that SDK (legacy BYOK). `Provider` accepts a
custom Go AI SDK provider without copying it or its credentials into the
generated manifest or Temporal input. In the current alpha, the authored
package is linked into both the site registration and durable worker binaries,
so custom provider construction must remain lazy and free of secret-loading
side effects; splitting transport metadata from worker-only executors belongs
to the hosted integration.

Direct AI agents stream `agent.text.delta` events and finish with one
`agent.output`. Set `Durable: true` to use the stable
`go-temporal-ai-sdk.AgentWorkflow`: every model and tool step becomes a
separate Temporal activity, selected through a queue-wide AgentID + compiled
revision resolver. The same HTTP/session contract is used in both modes.

Hosted review streaming is opt-in with the customer-owned durable update store.
GoBeyond composes that store with the host review publisher only inside a hosted
worker; local execution continues to use the same store without needing an
hosting service or platform credentials:

```go
var Agent = gbagents.DefineAI(gbagents.AIConfig{
  Model:          "openai/gpt-4o-mini",
  Durable:        true,
  DurableUpdates: customerDynamoConnector,
  OnReviewPublicationFailure: func(ctx context.Context, event updates.UpdateEvent, err error) {
    logger.ErrorContext(ctx, "agent review publication gap", "event_id", event.EventBase().EventID, "error", err)
  },
})
```

The durable commit remains authoritative. A later slot-socket publication
failure invokes `OnReviewPublicationFailure` and does not retry the model, tool
side effect, or committed customer write. Valkey, S3, KMS, and platform catalog
credentials are never passed to the agent worker.

A durable root agent with no `TaskQueue` uses `default`. A durable subagent with
no queue inherits its parent's queue; if it has parents on different queues the
compiler requires an explicit queue. Each tool likewise uses its explicit
`ToolConfig.TaskQueue` or inherits the owning agent queue. Tool-only queues emit
their own worker binary and appear in `dist/deploy/workers.json`.

`Realtime: true` currently remains durable, but receives a compiler-derived
agent-unique queue and uses bounded local-activity model/tool boundaries to
reduce dispatch latency. Realtime requires `Durable: true`; neither the agent
nor its tools may author a task queue. Local activities do not heartbeat, so
their start-to-close limits and worker drainage remain the enforcement
boundary. Ordinary remote model and tool activities heartbeat while running.

### Images in messages and tool results

Use a `file` part with a PNG or JPEG media type and an opaque application
reference. GoBeyond passes the resolved image as model content.

```json
{
  "messages": [
    {
      "role": "user",
      "parts": [
        { "type": "text", "text": "Check the footprint alignment." },
        { "type": "file", "mediaType": "image/png", "reference": "render-123" }
      ]
    }
  ]
}
```

Set `AIConfig.ResolveImage` to a function that validates the reference and opens
the image in your application's storage. Issue references to callers authorized
to view the image. Pass the authorized handle as `reference` and keep object
URLs and storage credentials inside your application. The runtime closes the
reader and permits up to 5 MiB per image and 16 attachments per model call.
The combined image budget is 5 MiB through the hosted gateway and 10 MiB
for direct provider connections.

For tools, have the handler return a reference and any application data needed
by the caller. Use `ToolConfig.ToModelOutput` to give the model text or JSON and
attach the image:

```go
ToModelOutput: func(_ string, _, output any) (ai.ToolResultOutput, error) {
    render := output.(RenderResult)
    return ai.ToolResultOutput{
        Type:  "text",
        Value: render.Summary,
        Files: []ai.ToolResultFile{{
            MediaType:            "image/png",
            ApplicationReference: render.Reference,
        }},
    }, nil
},
```

Use the same reference-only format for the tool's application result on durable
agents. The resolver runs in the model activity on each attempt. The hosted
OpenRouter Chat adapter sends tool images in a user message following the tool
results, and keeps each result paired with its original call.

### Realtime vs Gemini Live voice

`Realtime: true` is a **Temporal scheduling** choice (local-activity tool/model
boundaries on a dedicated `realtime-{agentId}` queue). It is **not** Gemini Live
audio.

Gemini Live voice requires a `voice` channel plus:

```go
var Agent = gbagents.DefineAI(gbagents.AIConfig{
  Model:     "google/gemini-2.5-flash",
  Inference: "google", // or "vertex"; Live reuses Inference (no LiveInference field)
  LiveModel: "gemini-3.8-live", // Gemini Developer API audio↔audio; see temporalruntime.DefaultGeminiLiveModel
  ToolModel: "gemini-3.1-flash-lite-preview",
  VoiceName: "Kore",
  Durable:   true,
  Realtime:  true,
})
```

For Gemini Developer API (`Inference: "google"`), prefer Live model id
`gemini-3.8-live` (migration from `gemini-3.1-flash-live-preview`). The sibling
reasoning Live id is `gemini-3.8-live-extended-thinking`. Vertex Live still uses
`gemini-live-2.5-flash-native-audio` until Live 3.x is available there.

The compiler rejects a `voice` channel without `LiveModel`, or `LiveModel`
without `ToolModel`. Manifest version is `v1alpha4` (`liveModel`, `toolModel`,
`voiceName`). Hosted Live runs through gbhost `POST /v1/agents/voice/start` and
a length-prefixed PCM stream; see `agents/voice` and the Live adapter in
`agents/temporalruntime`.

Session metadata overlays (snake_case): `instructions`, `voice_name`. Use
`agents.ResolveInstructions` / `ResolveVoiceName` before `StartConfig`.

For `Inference: "google"`, set `GOOGLE_GENERATIVE_AI_API_KEY` (and optionally
`GOBEYOND_LIVE_INFERENCE=google` on gbhost). Empty `Inference` defaults Live to
Vertex.

The compiler requires non-empty `instructions.md`, embeds it in generated Go,
and uses the finalized GoBeyond build identity as the durable runtime revision.
Workers resolve an exact AgentID + revision pair. A stale worker therefore fails
with the Temporal SDK's non-retryable runtime mismatch before it can execute a
different build's provider or tools. Hosted workers can opt into Temporal Worker
Deployment Versioning with both `GOBEYOND_TEMPORAL_DEPLOYMENT_NAME` and
`GOBEYOND_TEMPORAL_BUILD_ID`; all generated workflows default to pinned
versioning behavior. The hosting control plane must promote the complete queue
set and retain every old build until Temporal reports it drained. Merely setting
these variables without that rollout controller is not a safe hosted rollout.

Tools, skills, subagents, schedules, and channels are compiler-visible slots.
The compiler records their stable IDs in `.gobeyond/agents.json` and copies a
prompt-free deployment projection to `dist/deploy/agents.json`; instructions and
credentials are never included. Provider binding and scheduled invocation are
later layers. Put reusable application code under `internal/`, not imports
between authored agent packages.

## HTTP and TypeScript client

The generated Go server mounts the agent API at `/api/agents`. Start a session,
read its state, or consume its resumable SSE stream:

```bash
curl -sS http://localhost:3000/api/agents/support/sessions \
  -H 'content-type: application/json' \
  -d '{"input":{"message":"hello"}}'
```

The response contains `session`, `run`, and `eventsUrl`. SSE events have stable
session cursors and include `session.created`, `run.started`, `agent.output`,
and a terminal `run.completed`, `run.failed`, or `run.cancelled` event.

The browser-safe client uses the same contract:

```ts
import { createAgentClient } from "@go-beyond/agents"

const agents = createAgentClient()
const { session, run } = await agents.start({
  agentId: "support",
  input: { message: "hello" },
})

for await (const event of agents.events(session, { run })) {
  console.log(event.type, event.data)
}
```

The root TypeScript entry is Fetch-only. React and AI SDK v7 integrations use
`@go-beyond/agents/react` and `@go-beyond/agents/ai-sdk`; the protocol-v2
Temporal delivery connectors remain available through their dedicated exports.

## Identity and local development

Agents are private by default. A host must resolve an authenticated
`agents.Actor`; sessions are then owner-bound. `gobeyond dev` and
`gobeyond preview` enable a typed loopback-only development actor explicitly.
A deployed production server never enables that fallback from the request
address alone. Set `Public: true` only for an agent intentionally callable
without an authenticated owner.

For durable agents, run local Temporal and start `gobeyond dev` normally. The
generated queue pollers are shared with authored workflows, use physical queue
names such as `support__local`, and retry while user-managed Temporal is absent.
`--no-workflows` disables all local Temporal pollers; direct agents still work.
`gobeyond preview` uses the separate `support__preview` suffix for both the
site dispatcher and its supervised poller.

### Conversation identity in tools

Handlers created with `DefineTool` or `DefineToolWithCall` can read the
framework-supplied conversation identity using `gbagents.ToolSessionID(ctx)`:

```go
sessionID, ok := gbagents.ToolSessionID(ctx)
if !ok {
  return LookupOutput{}, errors.New("conversation identity unavailable")
}
return lookupForSession(ctx, actor.ID, sessionID, input.OrderID)
```

Use this ID for conversation-scoped limits and attribution, not authorization;
continue authorizing against the authenticated actor and current memberships.
Direct HTTP AI runs use the generated session ID. Durable AI tool execution
preserves that ID through its serialized tool context. Ordinary Live tools use
the runtime voice session ID, and current scoped voice dispatch uses its
validated context's session ID. Multiple runs in one conversation share the ID.

Actor metadata, client-supplied session metadata, model arguments, and tool-call
IDs never supply this value. Standalone tools, older durable payloads, and legacy
approved voice-action dispatch may have no ID. Handle `ok=false` explicitly;
do not manufacture a session identity or substitute the actor ID. Existing
callers continue working unchanged. Raw `ai.Tool.Execute` handlers do not
receive this helper's projection automatically; use the framework tool helpers.

## Current alpha limitations

Session and event storage is process-local in the public framework runtime;
hosted persistence belongs to the out-of-scope hosting integration. VoiceWrite
reservations and recoverable results are the exception: the worker write
ledger keeps a host-local replica for process restart, and production workers
attach a shared `VoiceWriteStore` with `RetainVoiceWriteAuthority` (hosted
persistence or product durable receipt lookup by `ToolWriteID`) so a
replacement host with empty local storage can reconcile without re-executing
the handler. Pending/unknown ledger rows refresh from that authority. If the
outcome cannot be established, the path fails closed. Durable
typed handlers keep their legacy one-activity workflow. Durable AI agents use
the released `github.com/Origens-Dev/go-ai` and
`github.com/Origens-Dev/go-temporal-ai-sdk` packages for granular
model/tool durability, cancellation, records, and terminal ownership. Tools
whose static or dynamic policy requires human approval are rejected at agent
registration in the current alpha: the durable workflow can wait on the signal, but the
native local event store cannot yet expose its pending interaction safely.
Native SSE currently carries session lifecycle, direct deltas, and final
output; shared protocol-v2 preview/replay and approval delivery are a hosting
adapter boundary rather than an in-process worker shortcut. Skills, subagents,
schedules, and non-HTTP channels remain compiler-visible extension slots for
later framework slices.

Worker Deployment Versioning promotion, exact-version wake/restore, drainage,
rollback, and old-version garbage collection remain hosting release gates. The
public adapter's pinned worker identity is scaffolding for that control plane,
not permission to drain a previous worker at deployment cutover.
