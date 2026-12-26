<p align="center"><img src="docs/banner.svg" alt="Asistente Alfred: mayordomo de voz para Alexa, con respuestas de Claude" width="100%"></p>

# Asistente Alfred

[![CI](https://github.com/fjlopezs/alexa-skill-for-claude/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/fjlopezs/alexa-skill-for-claude/actions/workflows/test.yml)
[![Coverage](https://github.com/fjlopezs/alexa-skill-for-claude/raw/badges/coverage.svg)](https://github.com/fjlopezs/alexa-skill-for-claude/actions/workflows/test.yml)

Personal Alexa custom skill (invocation: "asistente alfred") that answers questions with Claude, in Spanish, with a configurable voice (Amazon Polly "Andrés" by default).

## Layout

- `code/` — Lambda handler (Go, `provided.al2023`, arm64). Claude via `anthropic-sdk-go`, weather tool backed by [Open-Meteo](https://open-meteo.com/) and Claude web search for current information.
- `terraform/` — AWS resources (IAM role, Lambda, permission for Alexa, log group, DynamoDB memory table, S3 speech audio bucket), managed with [OpenTofu](https://opentofu.org/) 1.13 (version pinned in `.opentofu-version`), AWS provider 6.73.
- `interaction-model.es-MX.json`, `interaction-model.es-US.json` — Alexa interaction models (es-US is synced from es-MX).

## Setup

1. Create a custom skill in the [Alexa developer console](https://developer.amazon.com/alexa/console/ask) (locale es-MX, optionally es-US) and paste `interaction-model.es-MX.json` in the JSON Editor.
2. Store an [Anthropic API key](https://console.anthropic.com/) as an SSM SecureString:
   `aws ssm put-parameter --name /alfred/anthropic-api-key --type SecureString --value "$KEY"`
3. Fill `terraform/backend.hcl` and `terraform/terraform.tfvars` (see [Infrastructure](#infrastructure)), then `make zip init apply`.
4. Point the skill's endpoint to the Lambda ARN (`tofu output`) and build the model.

## Configuration (Lambda env vars)

| Variable | Purpose |
|---|---|
| `CLAUDE_MODEL` | Model ID (default `claude-haiku-5-5`) |
| `CLAUDE_EFFORT` | How much Claude may think before answering (default `low`; higher levels are slower, so Alfred asks for more time more often) |
| `API_KEY_PARAM` | SSM SecureString holding the Anthropic API key |
| `ALEXA_SKILL_ID` | Rejects requests from other skills |
| `DEFAULT_CITY` | City used for weather when none is said |
| `LOCATION_CITY`, `LOCATION_REGION`, `LOCATION_COUNTRY` | Approximate location to localize web search (optional) |
| `MEMORY_TABLE` | DynamoDB table for conversation memory (unset disables it) |
| `TIMEZONE` | User's timezone, used for the current date and to date past conversations |
| `POLLY_VOICE` | Amazon Polly voice ID, e.g. `Andres` or `Pedro` (unset uses only `ALEXA_VOICE`) |
| `POLLY_ENGINE` | Polly engine, must support the voice (default `generative`) |
| `ALEXA_VOICE` | Voice built into Alexa, used as fallback (default `Miguel`) |
| `AUDIO_BUCKET` | S3 bucket for the generated audio |

## Voice

Set `polly_voice`, `polly_engine` and `alexa_voice` in `terraform.tfvars` and run `make apply`; no code change is needed. See the [Polly voice list](https://docs.aws.amazon.com/polly/latest/dg/available-voices.html) for the engines each voice supports.

Alexa can't use most Polly voices directly, so the Lambda generates an MP3, stores it in a private bucket and plays it through a presigned URL valid for 10 minutes. Answers are deleted after a day; fixed phrases are generated once per voice and reused. If Polly fails or there is no time left, Alfred answers with `ALEXA_VOICE`. Polly is billed per character (see [pricing](https://aws.amazon.com/polly/pricing/)).

## i18n

Alfred speaks only Spanish today, and each deployment serves one language: the code only logs the request's `locale`. To adapt it to another language:

1. **Interaction model**: add the locale to the skill in the Alexa developer console, copy `interaction-model.es-MX.json` to `interaction-model.<locale>.json`, and rewrite the invocation name, sample utterances and `WeatherDay` values. Write what people actually say instead of translating word for word. Keep the intent names and the `query`, `city` and `day` slots, because the code uses them.
2. **Question prefixes** (`code/main.go`): Alexa sends only the slot value, so `questionIntents` restores the words before it ("qué es" → "what is"). Each prefix must match its intent's samples. If you add or remove question intents, update the map too.
3. **Prompt and phrases** (`code/main.go`): translate `system`, `systemPrompt`, `thinkingPhrases` and the fixed replies in `speak`, `respond`, `errorPhrase`, `answerText` and `code/later.go`. State the answer language explicitly in `system`.
4. **Memory** (`code/memory.go`): translate `weekdays` and the text in `memoryPrompt`, and adjust the date format.
5. **Weather** (`code/weather.go`): translate the tool description, errors, `weatherQuestion` and `wmo`, and change the geocoding `language`. For Fahrenheit or mph, set Open-Meteo's `temperature_unit` and `wind_speed_unit`, and rename the JSON fields that carry the unit (`temp_c`, `viento_km_h`…), because Claude reads them.
6. **Voice** (`terraform.tfvars`): set `polly_voice` to a voice in the new language, `polly_engine` to an engine it supports, and `alexa_voice` to a fallback that Alexa supports for that language. Also review `timezone` and the location settings.
7. **Tests**: update the expected texts in `code/*_test.go`, run `make test`, then `make apply` and `make deploy`. Build the model in the console and try it on a device.

To serve several languages from one deployment, group these texts and voices by language and choose them from `request.locale` (e.g. `es-MX` → `es`), with a default for unknown locales.

## Slow answers

Alexa waits about 8 seconds, and that can't be extended. If Claude hasn't answered after 5 seconds, the Lambda invokes itself in the background and Alfred asks "Necesito un poco más de tiempo, señor. ¿Continúo?". The background run starts the question over with up to 25 seconds and leaves the answer in the DynamoDB table for an hour. "Sí" (`AMAZON.YesIntent`) delivers it, "no" or a new question discards it. This needs `MEMORY_TABLE`; without it, Alfred apologizes when time runs out.

## Memory

Each question/answer is stored in DynamoDB (`alfred-memory`, key `user` + `ts`) with a 7-day TTL (`expires_at`). On every question, up to 20 Q/A pairs from previous sessions of the same Alexa user are added to the system prompt; the current session travels in the session attributes. Memory errors are logged and never fail a response.

## Build and deploy

```sh
make test     # go vet + go test
make deploy   # test, build linux/arm64, zip and upload to Lambda
make logs     # tail CloudWatch logs (SINCE=1h to go further back)
make help     # all targets
```

Defaults: `AWS_PROFILE=personal`, `AWS_REGION=us-east-1`, `FUNCTION=alfred-alexa-skill` (override on the command line).

## CI

`.github/workflows/test.yml` runs on every push and pull request: `gofmt` check, `go vet`, and `go test -race -shuffle=on` with coverage (per-function report in the job summary). A second job runs `tofu fmt -check` and `tofu validate`. On `main`, it renders the coverage badge and pushes it to the orphan `badges` branch, so the README needs no third-party service.

## Infrastructure

```sh
cp terraform/backend.hcl.example terraform/backend.hcl          # state bucket, region, profile
cp terraform/terraform.tfvars.example terraform/terraform.tfvars # skill ID, city, location
make init    # once
make plan
make apply
```

Both copies are gitignored. OpenTofu manages the function configuration; code is deployed with `make deploy` (`filename`/`source_code_hash` are ignored). The API key SSM parameter is created by hand and not managed, so the key never lands in state. State lives in an S3 bucket you create beforehand (versioned, encrypted, native S3 locking).

Interaction model changes are applied in the Alexa developer console (JSON Editor → Save → Build).

## License

[MIT](LICENSE)
