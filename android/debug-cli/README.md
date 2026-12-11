# tdbg: terminal debugger for the TurboLLM Android app

`tdbg` is a single static binary that runs **on the phone** (`adb shell` or Termux) and drives the
installed app (`com.turbollm`) from a terminal. It does what the app does: lists and loads models,
changes load settings and app settings, chats, downloads, and switches engines. It also shows what
the app doesn't, live: tokens/s every 0.5 s during a reply, prefill progress, the engine's own
timings, the exact llama.cpp options the model was loaded with, logs, and how Android schedules
the app's threads.

## It runs the app's code, not a copy of it

`tdbg` hosts nothing. It is an HTTP client of the app's own daemon (the Node daemon inside the app
process, `127.0.0.1:7000`), and sends it **the same requests the app's UI sends**:

- **Chat.** It creates the chat as the app does (`POST /api/v1/conversations`, with the Android
  default agent "Blank"). It sends the message to `/messages` with the same body, and follows the
  reply with the UI's own resume rules (`followChatTurn`: cursor, reset, lagged, 6 retries).
  Ctrl-C sends the same `/chat/stop`.
- **Load.** `tdbg load <key>` is the chat picker's load (`POST /api/v1/engine/start {modelKey}`).
  `tdbg load <key> k=v …` is the model dialog's Load. It saves the settings first, as "Remember
  these settings" does, then loads with them as `profileOverrides`.
- **Settings, profiles, engines, downloads, conversations.** The same routes and bodies as the
  matching screens.

Every body is built field for field from the web UI's code (`turbollm/web/src`): each builder
cites its source, and the tests check the bytes. The model therefore runs in the real app
process, with the same engine, environment, SELinux domain, cgroups and foreground-service
state, exactly as when you use the app.

Before `chat`, `perf`, `load` and `bench`, `tdbg` brings the app to the front, as you would to
use it (`am start` of its launcher activity), because Android gives an app on screen the `top-app`
cpuset. With the screen off, or another app in front, the app gets background scheduling and its
numbers are not comparable. `--no-foreground` turns this off. Every report shows the cpuset the
app actually had.

What `tdbg` cannot see:

- **The app UI's own choices.** A default agent, thinking budget or reasoning effort you picked
  in the app lives in the WebView. Set them with flags, or create the chat in the app and use
  `--conv <id>` (`tdbg conv list` shows the ids).
- **Two host-only routes.** The filesystem browser and the artifact screenshot answer only the
  app itself.

The only thing that goes to the engine directly is `engine-direct`: read-only GETs of llama-server's
`/props`, `/slots` and `/metrics` inside the app.

## Install and log in

```bash
adb push dist/tdbg-android-arm64 /data/local/tmp/tdbg
```
```bash
adb shell chmod 755 /data/local/tmp/tdbg
```

Use `tdbg-android-x86_64` on an x86_64 emulator.

The daemon needs an API key from anything that isn't the app itself. In the app, go to
**Customize → Connect → API keys → New key** and copy the key (it is shown once). Then:

```bash
adb shell /data/local/tmp/tdbg login tllm-...
```

The key is checked against the running app and stored `0600` in `/data/local/tmp/.tdbg/`
(`$TDBG_HOME` or `$HOME/.config/tdbg` under Termux). `$TDBG_KEY` or `--key` overrides it.
Revoking the key in the app ends its access.

Use `adb shell -t` for the interactive chat and the live status bar (`-t` gives a terminal):

```bash
adb shell -t /data/local/tmp/tdbg chat
```

## Commands

| | |
|---|---|
| `app status\|start\|restart\|stop` | The install (version, debuggable), the process (pid, cpuset, oom band), the screen, the daemon. `restart` gives a fresh process, which also means a fresh daemon. |
| `status [--watch]` | Engine, model, live generation, session t/s averages. |
| `models`, `model <key>` | The library; one model's resolved load profile, saved settings and fit. |
| `load <key> [k=v …]`, `unload`, `restart-engine` | Load as the app does and follow it live (state, engine log). |
| `profile get\|set\|reset <key> [k=v …]` | A model's saved load settings, e.g. `threads=4 ctx=8192 inAppLlama.mode=gpu inAppLlama.kvTypeK=q8_0 extraArgs+=--metrics`. |
| `settings get [path] \| set k=v …` | The app's settings, e.g. `modelDefaults.maxTokens=512 requestLog.captureBodies=true`. |
| `engines [use <id> [--stop]]` | In-app llama.cpp, LiteRT-LM, the spawned llama-server builds. |
| `chat [prompt]` | One-shot, piped, or an interactive REPL (`/help`). Live meter, final report. |
| `perf [prompt] -n N` | The same turn N times through the chat path, with distributions and `--csv`. |
| `bench <key>` | The app's auto-tune (spawned llama-server engines only). |
| `watch` | Dashboard every 0.5 s: engine, live generation, process threads/cores/clocks/thermal. It only reads, so run it beside the app. |
| `logs engine\|requests\|daemon\|llama [-f]` | Engine log (with the exact llama-server options), request log (per-request ttft and t/s), and on debug builds the daemon's and in-app llama.cpp's files. |
| `logcat [--all]` | The app process's logcat: `TurboLLM`, `TurboLLMSdk`, `turbollm-llama` (llama.cpp/ggml native output). |
| `proc [--watch]` | Every busy thread of the app (and of a spawned engine) with its core, nice and policy; cpuset, oom band, core clocks, thermal zones. |
| `hw [--watch]` | The daemon's hwstats and sysinfo. |
| `conv list\|show\|rm\|export` | Conversations; `export --debug` is the app's debug export. |
| `downloads [add\|pause\|resume\|cancel\|rm]` | The download queue. |
| `engine-direct props\|slots\|metrics\|get <path>` | Read-only GETs to the in-app llama-server (debug builds: its address is read from logcat). |
| `events` | The daemon's live invalidation stream. |
| `api METHOD PATH [-d JSON\|@file\|-]` | Any daemon route with the key; SSE answers are streamed. |

`tdbg help <command>` lists a command's flags. These flags work on any command:

- `--json` prints raw JSON (JSON lines for live output).
- `--interval 500ms` sets the live refresh period.
- `-v` logs every request, and `--trace-http` adds headers and bodies (the key redacted).
- `--package com.turbollm.test` targets a `.test` build.

## Live numbers

During a reply, `chat` and `perf` print one line every `--interval`. On a terminal it's a status
bar pinned under the text; otherwise it's a line of its own. `--meter json` and `--log file.jsonl`
give one JSON sample per tick.

```
  2.3s gen  | tok 150 | now  70.6 | 2s  73.0 | avg  72.9 t/s | ttft 0.21s | daemon tok 149 now  71.9 avg  73.0 | cpu 398% 4thr cores 4-7 top-app 2.84GHz 41C
```

| field | source |
|---|---|
| `tok`, `now`, `2s`, `avg`, `ttft` | The reply as it reaches `tdbg`: one token per streamed delta. `now` is the last interval, `2s` the app's own live counter (tokens in the last 2 s, divided by 2), `avg` since the first token. |
| `prompt n/N pp` | Prefill progress and prompt t/s, as the engine reports them. |
| `daemon tok/now/avg` | The daemon's own token count (`liveGeneration` in `/api/v1/status`): the engine→daemon rate, without the daemon→client hop. |
| `engine n_decoded` | With `--engine-slots` (debug builds): llama-server's own counter, read from `/slots` inside the app. |
| `cpu … cores … cpuset GHz C` | `/proc` of the app process (plus a spawned engine's): CPU% (100 = one core), threads above 15%, the cores they ran on, the cpuset, the busy cores' clock, the hottest zone. |
| `stalls` | Intervals in generation with no new token. |

After the reply, the report shows:

- **Engine timings,** as the app shows them: prompt and generation t/s, cached tokens, TTFT,
  context used, and draft acceptance when there is a draft model.
- **The live numbers summarized:** min, p10, p50, p90 and max per interval.
- **The app process:** CPU, cores and cpuset.
- **How the model was loaded:** the resolved profile and the engine log's `[turbollm]` lines,
  including the llama-server options the app passed.

## Recipe: the app's llama.cpp is slower than the standalone binary

1. **Check the app's scheduling.** Run `tdbg app status`, then `tdbg chat "…"` (add
   `--engine-slots` on a debug build for llama-server's own counter). The reports show the cpuset
   (`top-app` when on screen), the cores the threads ran on and their clocks. If the threads sit on the little cores, or the
   cpuset is not `top-app`, the gap is Android's scheduling, not llama.cpp.
2. **Find what the app actually loaded.** Run `tdbg model <key>` for the resolved profile,
   `tdbg logs engine | grep '\[turbollm\]'` for the options line, and `tdbg logcat --dump` for
   llama.cpp's own `system_info` and `n_threads`. On debug builds,
   `tdbg engine-direct props` shows `n_ctx`, the threads and the samplers as applied.
3. **Measure the app on a stable baseline.**

   ```bash
   adb shell -t /data/local/tmp/tdbg perf -n 5 --vary --csv /data/local/tmp/app.csv
   ```

   `--vary` keeps llama-server's prompt cache from serving identical prompts.
4. **Run the standalone binary with the same settings** (threads, ctx, batch, KV types, flash
   attention), from the same shell, with the screen on, and compare its t/s to `tdbg perf`'s.
5. **Change one setting at a time and measure again.** For example:

   ```bash
   adb shell /data/local/tmp/tdbg load <key> threads=4 inAppLlama.repack=false
   ```

   then run `perf` again. `tdbg proc --watch` in a second shell shows each thread's core while
   it runs.

## Termux

`tdbg` also runs in Termux, which reaches the daemon over `127.0.0.1` just as well. Android hides
other apps' `/proc` entries and logs from Termux, so `proc`, `watch`'s process part, `logcat`,
`app status`, the foreground step and `engine-direct`'s discovery only work under `adb shell`.
They say so when they cannot read something; pass `--no-proc` to skip them.

## Build and test

```bash
./build.sh
```
```bash
go test ./...
```

`build.sh` uses Go 1.24 or newer, standard library only, and writes `dist/tdbg-android-arm64` and
`dist/tdbg-android-x86_64`. The tests cover the SSE reader, the resume logic (drops, lagged,
replays), the request bodies against the web UI's, the meter, the `/proc` parsers, and the requests
`chat`, `load` and `settings` send, against a fake daemon.

Exit codes: 0 ok, 1 error, 2 usage, 130 interrupted.
