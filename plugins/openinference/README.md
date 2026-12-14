<img src="assets/icon.svg" width="64" height="64" alt="">

# OpenInference

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that records every request and response passing through the proxy as an [OpenInference](https://github.com/Arize-ai/openinference) span, and exports the spans over OTLP/HTTP. Every coding agent that uses the proxy then shows up in [Arize Phoenix](https://github.com/Arize-ai/phoenix), or in any OpenTelemetry backend.

Each proxied model call becomes one `LLM` span in its own trace, with the conversation, the tools offered, the reply, token counts, and who sent it. Within a session, a span records only the input that is new since the session's previous call (see [Repeated input](#repeated-input)). Streams are reduced to the final response. Export runs on a background queue, so a slow or unreachable collector never delays proxied requests, and the plugin never changes traffic.

## Install

You need a CLIProxyAPI build with plugin support (the official Docker image and the default release binaries have it) and plugins turned on in `config.yaml`. Add this repository's registry as a store source:

```yaml
plugins:
  enabled: true
  store-sources:
    - "https://raw.githubusercontent.com/lachieh/cliproxyapi-plugins/main/registry.json"
```

The plugin then appears in the management panel's plugin store as **OpenInference**. Install it there, or through the management API:

```sh
curl -X POST -H "Authorization: Bearer $MANAGEMENT_KEY" \
  "http://localhost:8317/v0/management/plugin-store/openinference/install"
```

To install by hand, download the zip for your platform from the newest `openinference/v*` [release](https://github.com/lachieh/cliproxyapi-plugins/releases), extract the library into `plugins/<os>/<arch>/` (for example `plugins/linux/amd64/openinference.so`), and restart CLIProxyAPI.

## Configure

Settings go under `plugins.configs.openinference`, and can also be edited in the management panel:

```yaml
plugins:
  enabled: true
  configs:
    openinference:
      enabled: true
      endpoint: "http://phoenix.lan:6006"
      project-name: coding-agents
      keys:
        laptop: "sk-cpa-laptop-..."   # a key from access.api-keys
        homelab-ci: "sk-cpa-ci-..."
```

| Key | Default | Description |
| --- | --- | --- |
| `endpoint` | `http://localhost:6006` | The OTLP/HTTP collector. A base URL gets `/v1/traces` appended. The default is Phoenix on the same machine. |
| `project-name` | `cliproxyapi` | The `openinference.project.name` resource attribute, which Phoenix uses as the project. |
| `service-name` | `cliproxyapi` | The OpenTelemetry `service.name`. |
| `keys` | none | Names for your client API keys (`name: key`), recorded as each span's `user.id`. The keys themselves are never exported. The names the management panel shows for keys can't be reused here: the panel keeps them in your browser and never sends them to CLIProxyAPI. |
| `skip-keys` | none | Names from `keys` whose requests are not exported, such as a service's bulk background calls that aren't agent work. |
| `headers` | none | Extra headers for each export request. Don't put secrets here; see [Authentication](#authentication). |
| `timeout-seconds` | `10` | Timeout for each export request. |
| `queue-size` | `128` | Requests buffered while the collector is slow. Requests beyond this are dropped and a warning is logged. |

Changes apply without a restart. An invalid config is logged and the previous settings stay in effect.

### Authentication

The exporter reads the standard OpenTelemetry environment variables `OTEL_EXPORTER_OTLP_HEADERS` and `OTEL_EXPORTER_OTLP_TRACES_HEADERS` from CLIProxyAPI's environment. Each is a comma-separated list of `key=value` pairs with percent-encoded values. This keeps an API key out of `config.yaml`, which is often checked in or shown in the management panel.

For Phoenix with authentication on, create a system API key in Phoenix (Settings, API Keys) and set:

```sh
OTEL_EXPORTER_OTLP_TRACES_HEADERS="authorization=Bearer%20<system API key>"
```

Phoenix then receives `Authorization: Bearer <system API key>`. When the same header is set in more than one place, `headers` in the config wins over `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, which wins over `OTEL_EXPORTER_OTLP_HEADERS`. Header names compare case-insensitively.

### Batching and size

A session's first span records its whole input twice (as `input.value` and as the flattened messages), so it can be several MiB; later spans in the session record only what changed. Phoenix's OTLP/HTTP endpoint has no request-size limit, but it reads and parses each request whole, so the plugin exports at most 8 spans per request, gzip-compressed. Responses over 16 MiB are not recorded. Use the HTTP port (6006), not Phoenix's gRPC port (4317), whose 4 MiB default message limit a long conversation can exceed.

## What gets recorded

| Client protocol | Span name | `llm.system` |
| --- | --- | --- |
| OpenAI Chat Completions (`/v1/chat/completions`) | `openai.chat.completions` | `openai` |
| OpenAI Responses (`/v1/responses`, HTTP and WebSocket) | `openai.responses` | `openai` |
| Anthropic Messages (`/v1/messages`) | `anthropic.messages` | `anthropic` |
| Gemini (`generateContent`, `streamGenerateContent`) | `google.generate_content` | `google` |

Each call is recorded in the client's protocol, whichever upstream served it: a Claude Code request routed to a Gemini model is an `anthropic.messages` span with `llm.provider` `google`. Requests in other protocols are recorded with their metadata but no messages. Model listings and token counting are not recorded.

### Attributes

| Attribute | Value |
| --- | --- |
| `openinference.span.kind` | `LLM` |
| `llm.system` | The client protocol's vendor (see above). |
| `llm.provider` | The upstream that served the request: `anthropic`, `openai` or `google`. Unset for generic OpenAI-compatible upstreams, which can be any host. |
| `llm.model_name` | The model the response names, or else the requested one. |
| `llm.request.model_name`, `llm.response.model_name` | The requested and the serving model, only when they differ (an alias, or a model pool). |
| `llm.invocation_parameters` | The request without its messages and tools, as JSON. |
| `llm.finish_reason` | The stop reason the response gave. |
| `llm.input_messages.*`, `llm.output_messages.*` | The messages, flattened. Input messages a span shares with an earlier span of its session are left out (see [Repeated input](#repeated-input)). Each message has `message.role`, `message.content` for a single text, or `message.contents.*` for several items or reasoning, `message.tool_calls.*`, `message.tool_call_id` and `message.name`. Anthropic `tool_result` blocks and Gemini function responses become `tool` messages. Reasoning is a `reasoning` content item with its signature or encrypted content. Inline base64 images and files are recorded by type only; their data is kept only in the `input.value` of spans that record the whole request. |
| `llm.tools.*` | `tool.name`, `tool.description` and the provider-native `tool.json_schema`. Left out when unchanged from the base span. |
| `llm.token_count.*` | `prompt`, `completion`, `total`, and where reported `prompt_details.cache_read`, `prompt_details.cache_write`, `prompt_details.audio`, `completion_details.reasoning`, `completion_details.audio`. Anthropic's cache tokens are folded into `prompt`, and Gemini's thinking tokens into `completion`, as OpenInference counts them. |
| `input.value` | The request body as the client sent it (`application/json`). A span with a base span records `{"input_messages": [...]}` instead: its recorded input messages, without inline image or file data. |
| `output.value` | The response body, or for a stream the reduced final response (`application/json`). |
| `session.id` | The coding agent's session (see below). |
| `user.id` | The name of the client API key, from `keys`. |
| `tag.tags` | The coding tool: `claude`, `codex`, `opencode`, `gemini`, or `cliproxyapi` when unrecognized. |
| `cliproxyapi.input.base_span_id` | The span this span's input extends. Set only when input was left out. |
| `cliproxyapi.input_messages.offset`, `cliproxyapi.input_messages.total` | The index, in the call's full input, of the first recorded non-system message, and the full input's length. |
| `cliproxyapi.input.system_omitted`, `cliproxyapi.input.tools_omitted` | Whether the system prompt or the tools were left out because they equal the base span's. |
| `metadata` | JSON: `harness`, `harness_version`, `cwd`, `agent_id` (a Claude Code subagent), `request_id`, `http_request_id`, `source_format`, `upstream_format`, `upstream_model`, `stream`, `status_code`, `outcome`. |

The coding tool and its version come from `User-Agent`. Codex names the app it runs in there instead when another app embeds it (T3 Code sends `t3code/<Codex version>`), so a request carrying Codex's `x-codex-*` headers counts as Codex whatever its `User-Agent`. The project directory (`cwd`) is read from the prompt, where Claude Code, OpenCode and Codex state it.

`session.id` comes from the first of these that is available:

1. Claude Code's session ID, from the `X-Claude-Code-Session-Id` header or `metadata.user_id`.
2. Codex's `session_id` header or `prompt_cache_key`.
3. A generic `X-Session-Id` header.
4. Otherwise, a hash of the conversation's system prompt and first message. The hash stays the same as later turns resend the history, so they land in the same session.

### Repeated input

Coding agents resend the whole conversation on every call, so recording each call's full input stores a session's history once per call. Instead, the plugin keeps hashes (never content) of the input of each session's recent spans, and a span records only:

- the input messages after the longest prefix it shares with an earlier span of the session (its base span),
- the system prompt (the leading `system` messages), when it differs from the base span's,
- the tools, when they differ from the base span's.

Spans are matched by `session.id`, the client API key's name, the client protocol, and for a Claude Code subagent its `agent_id`. Each session keeps up to 4 recent conversations, so side requests such as title generation don't reset the main one. Up to 2048 sessions are kept, and a session idle for 6 hours is forgotten. A span with no base records its whole input as before: the first call of a session, a call with no session ID, one after a plugin restart or reconfigure, and one whose conversation shares nothing with the session's recent spans. After compaction or an edit, a span records from the first message that differs.

To rebuild a span's full input, start from its base span's full input (rebuilt the same way), replace its system messages with this span's when `cliproxyapi.input.system_omitted` is false, keep the first `cliproxyapi.input_messages.offset` messages, and append this span's non-system input messages. The tools are the base span's when `cliproxyapi.input.tools_omitted` is true. Overlapping calls of one session can record a few messages twice, but each span leaves out only messages its base span's input holds. If a base span fails to export, the spans built on it can't be rebuilt.

### Failed requests

A request that fails is recorded with status `ERROR` and the upstream's error as the status message. A stream that fails partway keeps its request and whatever output it produced. A non-streaming request that fails before any response has only its model, key, timings and status: the host doesn't pass the request body to a plugin for a request that never got a response, so there are no messages and no session ID. A stream the client abandons is recorded with what it produced, with status unset.

## Develop

From the repository root:

```sh
go test -race ./plugins/openinference/...
go build -buildmode=c-shared -o dist/openinference.dylib ./plugins/openinference   # .so on Linux, .dll on Windows
```

The plugin is a Go `c-shared` library loaded through CLIProxyAPI's C ABI, which lives in the repository's `internal/cabi`. It uses these hooks, and changes nothing in any of them:

- `request.intercept_after` reads which upstream and model a request was routed to. The plugin asks the host to leave out the request body.
- `response.intercept_after` captures non-streaming responses.
- `response.intercept_stream_chunk` captures streamed chunks.
- `request.complete` ends the request and queues its span.

The code is in these packages under `plugins/openinference/internal`:

| Package | Purpose |
| --- | --- |
| `capture` | Assembles the hook calls into complete exchanges. |
| `llm` | Reads each protocol's requests and responses, and reduces streams. |
| `identity` | Works out the coding tool, session, project and key name. |
| `delta` | Reduces each span's input to what is new in its session. |
| `span` | Builds the span's OpenInference attributes. |
| `export` | Queues exchanges and exports spans with the OpenTelemetry SDK. |
| `config` | Parses the plugin config and the `OTEL_*` header variables. |

Releases are cut with an `openinference/v<version>` tag; see the repository README.

## License

MIT
