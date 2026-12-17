# agentgateway

One OpenAI-compatible address for every agent in an AgentHotel, in front of the providers configured in the hotel's panel.

An agent asks for `liteit/auto` or `openrouter/deepseek/deepseek-v4-flash`. The gateway reads the provider from the part before the first slash, sends the rest as the model to that provider with the provider's key, and passes the answer back as it comes, streams included. When a provider changes its address or key, it changes in the panel and in the gateway, and no agent has to be touched.

It is a single Go binary with no dependencies and an image of about 20 MB.

## Where the providers come from

The gateway keeps no list of its own. Deployed in the hotel with `INJECT_PROVIDER_ENV=true`, it receives the panel's providers as environment variables, the same ones a guest gets:

- `<SLUG>_API_KEY` with `<SLUG>_BASE_URL` for an own OpenAI-compatible endpoint (for example `LITEIT_API_KEY`, `LITEIT_BASE_URL`, `LITEIT_MODELS`)
- `<SLUG>_API_KEY` alone for a built-in (OpenAI, OpenRouter, Anthropic, Gemini, DeepSeek, Groq, xAI, Mistral, Z.ai), whose address the gateway knows

A provider added in the panel reaches every agent once the gateway is redeployed. `GATEWAY_PROVIDERS` limits which ones are offered.

## The agents' side

In the panel, add a provider named `hotel` (an OpenAI-compatible one) with:

- base URL: `http://<gateway container>:8080/v1`
- key: the gateway's `GATEWAY_TOKEN`

Every guest then gets `HOTEL_API_KEY` and `HOTEL_BASE_URL`, and a model is written `hotel/liteit/auto`: provider `hotel`, model `liteit/auto`. The gateway ignores its own `HOTEL_*` variables, and a request that has already passed it once is refused, so a misconfiguration cannot loop.

## Who called

On a Docker network the embedded DNS answers a reverse lookup with the caller's container name, and the hotel names a guest's container `agenthotel-<runtime>-<guest>-<id>`. So each request is logged under the guest's name without a key per guest.

## Usage

One JSON line per request in `/data/usage-YYYY-MM.jsonl`: time, caller, model, provider, status, duration, time to first byte, tokens, and the start of an error (keys masked). What was asked and answered is never written.

```
curl -H "Authorization: Bearer $GATEWAY_TOKEN" http://<gateway>:8080/usage?days=7
```

gives totals per guest and per model. Token counts come from the provider's `usage`. A streamed answer has one only when the caller asks for it (`stream_options.include_usage`), unless `GATEWAY_STREAM_USAGE=true` asks on its behalf.

## Endpoints

| | |
|---|---|
| `POST /v1/*` | forwarded: chat/completions, completions, embeddings, responses, any JSON body with a `model` |
| `GET /v1/models` | every provider's models as `<slug>/<model>`, read from each provider and kept five minutes |
| `GET /usage?days=N` | totals per guest and per model |
| `GET /health` | no key needed |

Everything but `/health` takes `Authorization: Bearer <GATEWAY_TOKEN>` or `X-Api-Key`.

## Settings

| Variable | Default | |
|---|---|---|
| `GATEWAY_TOKEN` | (required) | the key agents use, at least 16 characters |
| `GATEWAY_PORT` | `8080` | |
| `GATEWAY_SELF` | `hotel` | the gateway's own provider name in the panel, never forwarded to |
| `GATEWAY_PROVIDERS` | all | comma-separated slugs to offer |
| `GATEWAY_DEFAULT_PROVIDER` | none | where a model without a known provider prefix goes |
| `GATEWAY_STREAM_USAGE` | `false` | ask streaming providers for token counts on the caller's behalf |
| `GATEWAY_HEADER_TIMEOUT` | `600` | seconds to wait for a provider to start answering |
| `GATEWAY_MAX_BODY_MB` | `64` | largest request, screenshots included |
| `GATEWAY_DATA` | `/data` | where the usage log is kept |

## Development

```
docker run --rm -v "$PWD":/src -w /src golang:1.26 go test ./...
```

MIT licensed.
