# t10 LiveKit Agent

> **Part of [t10](https://github.com/tactenai/t10)**, the self-hosted platform for AI agents that act for a whole team, each with the permissions of the person who asked. Start there to run everything in about five minutes, and star it if it helps.

A real-time voice agent written in Go: it joins [LiveKit](https://livekit.io) rooms and talks with people, streaming speech-to-text, an LLM and text-to-speech, and stops talking the moment the caller does.

[![test](https://github.com/tactenai/t10-livekit-agent/actions/workflows/test.yml/badge.svg)](https://github.com/tactenai/t10-livekit-agent/actions/workflows/test.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-1.27-00add8.svg)

## Why this one

- **Go, end to end.** LiveKit's own Agents framework is for Python and Node.js. This is a voice agent for teams who run Go: one process, plain environment variables, OpenTelemetry built in.
- **Barge-in that works.** When the caller starts speaking, in-flight LLM and TTS work is cancelled and queued audio is dropped, and the engine's race tests hold it to that.
- **Three ways to talk in one room.** Live calls (full-duplex audio), voice messages (audio in, spoken reply out) and text chat, sharing one conversation.
- **Bring your own models.** STT, LLM and TTS are interfaces. Adapters ship for any OpenAI-compatible LLM, OpenAI speech, and Alibaba DashScope / Qwen realtime speech.
- **Transport-agnostic engine.** `internal/engine` handles turn taking, buffering and interruption with no WebRTC or LiveKit in it, so it's testable on its own.

It is part of [t10](https://github.com/tactenai/t10), a platform for running AI agents for a team, where it can also hand each turn to a full agent (`LLM_PROVIDER=agent_pi`). On its own it calls the LLM directly.

## Quick start

You need Go 1.27.4 (an older Go downloads it), Docker for the LiveKit dev server, the Opus libraries, and a model key: an OpenAI key covers all three of STT, LLM and TTS.

```bash
brew install opus opusfile pkgconf      # Debian/Ubuntu: apt-get install libopus-dev libopusfile-dev pkg-config
git clone https://github.com/tactenai/t10-livekit-agent && cd t10-livekit-agent
cp .env.example .env                    # then set, for OpenAI:
#   STT_PROVIDER=openai  TTS_PROVIDER=openai
#   OPENAI_BASE_URL=https://api.openai.com/v1  OPENAI_API_KEY=sk-...  OPENAI_MODEL=gpt-4.1-mini
docker compose up -d livekit-server     # LiveKit dev server on ws://localhost:8890; give it a few seconds
go run ./cmd/t10-livekit-agent          # joins any room with someone in it

# In another terminal: talk to it
go run ./cmd/testclient text -room demo -msg "Hello! Tell me about yourself."
```

Keep the `.env.example` defaults (`qwen` for STT and TTS) to use DashScope instead: set `DASHSCOPE_API_KEY`, and `OPENAI_*` to DashScope's compatible endpoint, as the example file does. [Using the test client](#using-the-test-client) shows voice messages and simulated live calls with barge-in.

---

## Features

- **Three Modalities in One Room**:
  - **Live Calls**: Real-time bidirectional WebRTC audio with streaming STT, LLM generation, sentence chunking, parallel TTS synthesis, and barge-in handling.
  - **Voice Messages**: Single-turn audio message processing (inbound audio file/stream → outbound speech reply).
  - **Text Chat**: Fast text messaging with streaming replies and synchronized conversation memory.
- **Transport-Agnostic Engine**:
  - `internal/engine` manages conversation history, turn taking, audio buffering, and barge-in state without any dependency on WebRTC or LiveKit.
- **Pluggable Model Providers**:
  - Clean interfaces for `STTProvider`, `LLMProvider`, and `TTSProvider`.
  - Built-in support for OpenAI-compatible endpoints, OpenAI speech, and Alibaba DashScope / Qwen Realtime APIs.
- **Barge-in / Interruption Support**:
  - Rapid cancellation of in-flight LLM/TTS generation and instant playback drain when caller speech is detected.
- **Built-in Observability**:
  - OpenTelemetry tracing and metrics with session and turn IDs propagated across all modalities and turns.
  - Pre-configured Grafana LGTM (Loki, Grafana, Tempo, Mimir) stack via Docker Compose.

---

## Architecture Overview

```
                      ┌────────────────────────┐
                      │  LiveKit Room / WebRTC │
                      └───────────┬────────────┘
                                  │ (Audio tracks, Data packets)
                                  ▼
                      ┌────────────────────────┐
                      │    internal/livekit    │
                      │  (Transport Adapter)   │
                      └───────────┬────────────┘
                                  │ (Ports: AudioSource, Sink)
                                  ▼
                      ┌────────────────────────┐
                      │    internal/engine     │
                      │ (Conversation State &  │
                      │  LiveCallController)   │
                      └───────────┬────────────┘
                                  │
         ┌────────────────────────┼────────────────────────┐
         ▼                        ▼                        ▼
┌─────────────────┐      ┌─────────────────┐      ┌─────────────────┐
│   STTProvider   │      │   LLMProvider   │      │   TTSProvider   │
│ (Qwen / Custom) │      │ (OpenAI / Qwen) │      │ (Qwen / Custom) │
└─────────────────┘      └─────────────────┘      └─────────────────┘
```

- **`cmd/t10-livekit-agent`**: The daemon process connecting to a LiveKit room.
- **`cmd/testclient`**: An interactive CLI test harness to exercise text, voice, and live call modes against a running agent.
- **`internal/engine`**: Turn controller, VAD speech detection, utterance coalescing, sentence chunking, and playback pacing.
- **`internal/livekit`**: Subscribes to participant tracks, translates audio frames to Opus/PCM, and implements engine audio sinks.
- **`internal/provider`**: Provider registry and adapters.
- **`internal/telemetry`**: Context-propagated distributed tracing, latency spans, and log handlers.

---

## Run everything with Docker Compose

`docker compose up --build` runs the LiveKit dev server, the agent and a Grafana observability stack, with the keys in `.env`:

- **LiveKit Server**: `ws://localhost:8890` (host ports 8890-8892, so it doesn't collide with another LiveKit dev server)
- **Grafana Dashboard**: `http://localhost:3002`

The agent joins every room with someone in it within about a second, and leaves
five seconds after it empties. Run one process per LiveKit server: a second would
join the same rooms under the same identity. To run `TestServeJoinsACallAlreadyUnderWay`,
set `T10_MESSAGE_SMOKE=1` with no agent running on that server, or that agent answers instead.

---

## Using the Test Client

The repository includes a test client (`cmd/testclient`) to test the agent across all three modes:

```bash
# Text message test
go run ./cmd/testclient text -room voice-agent-demo -msg "Hello! Tell me about yourself."

# Voice message test (WAV file in, WAV file reply out)
go run ./cmd/testclient voice -room voice-agent-demo -file sample.wav -out reply.wav

# Simulated live call (streams audio with simulated interruption)
go run ./cmd/testclient live -room voice-agent-demo -file sample.wav -out reply.wav \
    -interrupt-file interrupt.wav -interrupt-after 5
```

---

## Running Tests

Run the full test suite:

```bash
go test ./...
```

Run race detector on the engine state machine:

```bash
go test -race ./internal/engine -run TestLiveCallController_BargeIn
```

---

## Project Structure

```
t10-livekit-agent/
├── cmd/
│   ├── t10-livekit-agent/ # Voice agent main entrypoint
│   └── testclient/        # CLI client for testing text, voice, and live calls
├── deploy/                # Deployment configs and Prometheus/Grafana provisions
├── docs/                  # Detailed design and UX specifications
│   ├── design.md          # Wire protocol and architecture deep dive
│   ├── live-call-ux.md    # Real-time audio performance and barge-in invariants
│   └── text-voice-ux.md   # Text and voice message UX guidelines
├── internal/
│   ├── audio/             # PCM/WAV processing, Opus codec bindings, and VAD
│   ├── authclient/        # Service tokens from t10's auth server (agent_pi mode)
│   ├── config/            # Environment and runtime configuration
│   ├── engine/            # Transport-agnostic conversation & turn pipeline
│   ├── livekit/           # LiveKit room adapter and track subscriber
│   ├── provider/          # STT, LLM, and TTS provider registry & backends
│   ├── roomauth/          # LiveKit token generation
│   ├── roomprotocol/      # Shared topic and attribute definitions
│   └── telemetry/         # OpenTelemetry tracing, metrics, and session/turn IDs
├── compose.yml     # Local orchestration for LiveKit, Agent, and LGTM
├── Dockerfile             # Multi-stage production container build
└── go.mod
```

---

## Contact

Questions, feedback or commercial enquiries: [hi@tacten.ai](mailto:hi@tacten.ai).

## License

This project is licensed under the [Apache License 2.0](LICENSE).
