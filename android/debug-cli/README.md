# tdbg: command-line debugger for the TurboLLM Android app

`tdbg` is a single static binary that runs **on the phone** (`adb shell` or Termux) and drives the
installed app (`com.turbollm`) from the command line. It does what the app does: lists and loads
models, changes load settings and app settings, chats, downloads, and switches engines. It also
reports what the app doesn't show, live: tokens/s every 0.5 s during a reply, prefill progress,
the engine's own timings, how the model was loaded, logs, and how Android schedules the app's
threads.

It is built for scripts and agents, not for a person at a terminal. It is non-interactive:
arguments in, records out. It never prompts, never redraws, never uses terminal escapes, and
behaves the same with or without a terminal. Nothing is read from stdin unless an argument says
`-`.

## It runs the app's code, not a copy of it

`tdbg` hosts nothing. It is an HTTP client of the app's own daemon (the Node daemon inside the app
process, `127.0.0.1:7000`), and sends it **the same requests the app's UI sends**:

- **Chat.** It creates the chat as the app does (`POST /api/v1/conversations`, with the Android
  default agent "Blank"). It sends the message to `/messages` with the same body, and follows the
  reply with the UI's own resume rules (`followChatTurn`: cursor, reset, lagged, 6 retries).
  `--stop-after`, SIGINT and SIGTERM send the Stop button's `/chat/stop`.
- **Load.** `tdbg load <key>` is the chat picker's load (`POST /api/v1/engine/start {modelKey}`).
  `tdbg load <key> k=v …` is the model dialog's Load. It saves the settings first, as "Remember
  these settings" does, then loads with them as `profileOverrides`.
- **Settings, profiles, engines, downloads, conversations.** The same routes and bodies as the
  matching screens.

Every body is built field for field from the web UI's code (`turbollm/web/src`): each builder
cites its source, and the tests check the bytes. The model therefore runs in the real app
process, with the same engine, environment, SELinux domain, cgroups and foreground-service
state, exactly as when the app is used.

Before `chat`, `perf`, `load` and `bench`, `tdbg` brings the app to the front, as a user would
(`am start` of its launcher activity), because Android gives an app on screen the `top-app`
cpuset. With the screen off, or another app in front, the app gets background scheduling and its
numbers are not comparable. `--no-foreground` turns this off. The `sample` and `process` records
show the cpuset the app actually had.

What `tdbg` cannot see:

- **The app UI's own choices.** A default agent, thinking budget or reasoning effort picked in the
  app lives in the WebView. Set them with flags, or create the chat in the app and use
  `--conv <id>` (`tdbg conv list` gives the ids).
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

## Output

One record per line, written in order as things happen, never rewritten:

```
kind key=value key="quoted value" … payload=<raw JSON or log line>
```

- **logfmt** by default. `--json` writes the same records as JSON lines:
  `{"kind":"…","key":value,…}`, with numbers, booleans and payloads typed.
- **Keys come in a fixed order per kind.** A value that is absent is left out, never written as a
  placeholder.
- **Quoting.** A string with a space, `"`, `=`, `\` or a control character is Go-quoted
  (`text="a \"b\"\nc"`). A JSON value (an array, an object) is a string too, so it is quoted when
  it contains `"`; `--json` keeps it as JSON.
- **Payloads.** A raw payload (an SSE frame's data, a response body, a log line) is the record's
  last field, written verbatim to the end of the line (newlines as `\n`). With `--json` it is
  embedded as JSON when it is JSON.
- **Units.** Times ending in `_s` are seconds and in `_ms` milliseconds. Rates are tokens/s
  (`_tps`). `cpu_pct` is 100 per busy core. Wall-clock times (`t=` on watchers, `ts=`) are
  RFC 3339 with milliseconds; `t=` on a chat turn is seconds since the turn was sent.
- **Streams.** Records go to stdout. `error` and `warning` records, and the `http_*` records of
  `-v`/`--trace-http`, go to stderr.
- **Exit status.** 0 ok, 1 failed, 2 usage, 130 interrupted.

Errors are records too:

```
error type=api status=401 code=api_key_required message="…" hint="…"
error type=unreachable message="…" hint="nothing answers on 127.0.0.1:7000: is the app running? …"
error type=usage message="flag provided but not defined: -x"
error type=failed message="…"
```

`tdbg help <command>` lists every record kind a command writes, with its keys.

## Commands

| | |
|---|---|
| `app status\|start\|restart\|stop` | The install (version, debuggable), the process (pid, cpuset, oom band), the screen, the daemon. `restart` gives a fresh process, which also means a fresh daemon. |
| `status` | One `status` record: engine, model, live generation, session t/s averages. |
| `models`, `model <key>` | The library; one model's resolved, saved and automatic load profile and its fit. |
| `load <key> [k=v …]`, `unload`, `restart-engine` | Load as the app does and follow it (`load_state`, `engine_log`, `loaded`). |
| `profile get\|set\|reset <key> [k=v …]` | A model's saved load settings, e.g. `threads=4 ctx=8192 inAppLlama.mode=gpu inAppLlama.kvTypeK=q8_0 extraArgs+=--metrics`. |
| `settings get [path] \| set k=v …` | The app's settings, one `setting path=… value=…` record each. |
| `engines [use <id> [--stop]]` | In-app llama.cpp, LiteRT-LM, the spawned llama-server builds. |
| `chat <prompt\|->` | One turn through the chat pipeline: live `sample` records, then the report. |
| `perf [prompt] -n N` | The same turn N times through the chat pipeline: `perf_run` and `perf_summary` records, `--csv`. |
| `bench <key>` | The app's auto-tune (spawned llama-server engines only). |
| `watch [--count N]` | Every interval: the daemon's status and the app process's threads, cores, clocks and thermal. It only reads, so it can run beside the app. |
| `logs engine\|requests\|daemon\|llama [-f]` | Engine log, request log (per-request ttft and t/s), and on debug builds the daemon's and in-app llama.cpp's files. |
| `logcat [--all] [--dump]` | The app process's logcat, parsed: `TurboLLM`, `TurboLLMSdk`, `turbollm-llama` (llama.cpp/ggml native output). |
| `proc [--watch]` | Every busy thread of the app (and of a spawned engine) with its core, nice and policy; cpuset, oom band, core clocks, thermal zones. |
| `hw [--watch]` | The daemon's hwstats and sysinfo. |
| `conv list\|show\|rm\|export` | Conversations; `export --debug` is the app's debug export. |
| `downloads [add\|pause\|resume\|cancel\|rm]` | The download queue; `--watch` until nothing is downloading. |
| `engine-direct props\|slots\|metrics\|get <path>` | Read-only GETs to the in-app llama-server (debug builds: its address is read from logcat). |
| `events` | The daemon's live invalidation stream. |
| `api METHOD PATH [-d JSON\|@file\|-]` | Any daemon route with the key; SSE answers are streamed as `sse` records. |
| `version` | `version tdbg=… go=… os=… arch=…` |

These flags work on any command, anywhere on the line:

- `--json`: JSON lines instead of logfmt.
- `--interval 500ms`: the sampling period of live records.
- `-v`: an `http_request`/`http_response` record (stderr) per request. `--trace-http` adds
  headers and bodies (the key redacted).
- `--package com.turbollm.test`: target a `.test` build. `--port`, `--key`, `--no-foreground`.

Commands that follow something until interrupted (`events`, `logs -f`, `logcat`, `watch`,
`proc --watch`, `hw --watch`, `engine-direct --watch`) end cleanly on SIGINT or SIGTERM. The
sampling ones also take `--count N`. Otherwise use `timeout`.

## A chat turn

```bash
adb shell /data/local/tmp/tdbg chat "Explain photosynthesis."
```

```
load engine_id=llama.cpp-cpu engine_name="In-app llama.cpp" engine_kind=sdk model_key="…" quant=Q4_K_M ctx=4096 app_pid=12345 daemon_version=1.16.2
profile ctx=4096 threads=4 inAppLlama.mode=cpu inAppLlama.kvTypeK=f16 …
engine_option line=… system_info: n_threads = 4 (n_threads_batch = 4) / 8 | CPU : NEON = 1 | ARM_FMA = 1 | …
turn conv=… mode=send model="…" prompt_chars=23 interval_s=0.5
sample t=0.5 phase=gen tok=27 now_tps=53.5 roll2_tps=13.5 avg_tps=83 ttft_s=0.177 stalls=0 pp_processed=36 pp_total=36 pp_pct=100 pp_tps=0 daemon_phase=gen daemon_tok=27 cpu_pct=397 busy_threads=4 cores=4-7 cpuset=/top-app oom=0 mhz=2841 max_mhz=3187 temp_c=41.2 temp_zone=cpu-1-0 top_thread="llama-worker(4711) 99%"
sample t=1 …
reply chars=424 text="…"
result conv=… run=… state=done wall_s=3.684
timings source=engine prompt_tokens=47 cached_tokens=25 prompt_ms=57.5 prompt_tps=382.4 gen_tokens=259 gen_ms=3597.6 gen_tps=71.99 ttft_ms=155 total_ms=3662 ctx_used=306 ctx_max=4096
client tokens=253 reasoning_tokens=0 first_frame_s=0.011 ttft_s=0.165 span_s=3.492 avg_tps=72.17 inst_tps_n=6 inst_tps_min=62.2 inst_tps_p10=67.05 inst_tps_p50=73.05 inst_tps_p90=76.85 inst_tps_max=77.9 inst_tps_mean=72.32 stalls=0 reconnects=0
daemon avg_tps=72.3 inst_tps_n=6 …
process cpu_pct_n=7 cpu_pct_min=391.6 … cores=4-7 cpusets=/top-app
```

The `sample` fields, one record every `--interval`:

| field | source |
|---|---|
| `tok`, `now_tps`, `roll2_tps`, `avg_tps`, `ttft_s` | The reply as it reaches `tdbg`: one token per streamed delta. `now_tps` is the last interval, `roll2_tps` the app's own live counter (tokens in the last 2 s, divided by 2), `avg_tps` since the first token. |
| `pp_processed`, `pp_total`, `pp_pct`, `pp_tps` | Prefill progress and prompt t/s, as the engine reports them. |
| `daemon_phase`, `daemon_tok`, `daemon_now_tps`, `daemon_avg_tps` | The daemon's own token count (`liveGeneration` in `/api/v1/status`): the engine→daemon rate, without the daemon→client hop. |
| `engine_decoded`, `engine_now_tps` | With `--engine-slots` (debug builds): llama-server's own counter, read from `/slots` inside the app. |
| `cpu_pct`, `busy_threads`, `cores`, `cpuset`, `oom`, `mhz`, `max_mhz`, `temp_c`, `temp_zone`, `top_thread` | `/proc` of the app process (plus a spawned engine's): CPU, threads above 15 %, the cores they ran on, the cpuset, the busy cores' clock, the hottest zone. |
| `stalls` | Intervals in generation with no new token. |

The report records come after the reply:

- **`timings`:** the engine's own numbers, as the app shows them: prompt and generation t/s,
  cached tokens, TTFT, context used, and draft acceptance with a draft model.
- **`client`, `daemon`, `engine_slots`, `process`:** the live numbers summarized (n, min, p10,
  p50, p90, max, mean per interval).
- **`load`, `profile`, `engine_option`:** how the model was loaded, written before the turn. They
  give the resolved profile, the engine log's `[turbollm]` lines, and llama.cpp's report of what
  it applied: threads, devices, context, KV cache.

Other records appear as things happen: `tool_call`, `notice`, `compaction`, `reconnect`, `reset`,
`stop`, and with `--events` a `frame` per SSE frame. `--no-meter`, `--no-text`, `--no-context` and
`--no-proc` leave parts out; `--log file.jsonl` also appends the samples to a file.

## Recipe: the app's llama.cpp is slower than the standalone binary

1. **Check the app's scheduling.** Run `tdbg app status`, then `tdbg chat "…"` (add
   `--engine-slots` on a debug build for llama-server's own counter). The `sample` and `process`
   records give the cpuset (`/top-app` when on screen), the cores the threads ran on and their
   clocks. If the threads sit on the little cores, or the cpuset is not `top-app`, the gap is
   Android's scheduling, not llama.cpp.
2. **Find what the app actually loaded.** The `profile` and `engine_option` records of the chat
   give the resolved profile and llama.cpp's `system_info` (threads). `tdbg model <key>` has the
   saved and automatic profiles. `tdbg logcat --dump` has the in-app engine's native log. On
   debug builds, `tdbg engine-direct props` shows `n_ctx`, the threads and the samplers as
   applied.
3. **Measure the app on a stable baseline.**

   ```bash
   adb shell /data/local/tmp/tdbg perf -n 5 --vary --runs-only --csv /data/local/tmp/app.csv
   ```

   `--vary` keeps llama-server's prompt cache from serving identical prompts.
4. **Run the standalone binary with the same settings** (threads, ctx, batch, KV types, flash
   attention), from the same shell, with the screen on. Compare its t/s to the `perf_summary`
   records.
5. **Change one setting at a time and measure again.** For example:

   ```bash
   adb shell /data/local/tmp/tdbg load <key> threads=4 inAppLlama.repack=false
   ```

   then run `perf` again. `tdbg proc --watch` in a second shell gives each thread's core while it
   runs.

## Termux

`tdbg` also runs in Termux, which reaches the daemon over `127.0.0.1` just as well. Android hides
other apps' `/proc` entries and logs from Termux, so `proc`, `watch`'s process records, `logcat`,
`app status`, the foreground step and `engine-direct`'s discovery only work under `adb shell`.
They write a `warning` record when they cannot read something; pass `--no-proc` to skip them.

## Build and test

```bash
./build.sh
```
```bash
go test ./...
```

`build.sh` uses Go 1.24 or newer, standard library only, and writes `dist/tdbg-android-arm64` and
`dist/tdbg-android-x86_64`. The tests cover:

- the SSE reader;
- the resume logic (drops, lagged, replays);
- the request bodies against the web UI's;
- the meter and the record format;
- the `/proc` parsers;
- the requests and records of `chat`, `load` and `settings`, against a fake daemon.
