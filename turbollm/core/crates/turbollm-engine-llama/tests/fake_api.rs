//! The llama backend's own logic over a scripted engine library (C ABI 5): how a load becomes
//! llama-server options and a placement, what the model reports, how a typed reply is read from
//! llama-server's chat stream, how requests pass through to the server, and how cancels, unloads
//! and panics leave no request, response or server behind.

mod support;

use std::path::Path;
use std::sync::Arc;
use std::sync::atomic::{AtomicU32, Ordering};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use turbollm_engine::{
    AbortSignal, Backend, CancelFlag, EngineError, EngineEvent, EngineKind, FinishReason,
    FlashAttention, GenerationParams, KvAllocation, KvCacheType, LlamaGpuApi, LlamaMode,
    LlamaSettings, LoadControl, MODEL_NOT_LOADED, ModelInfo, NativeBackend, NativeModel,
    REPLY_CANCELLED, ServeRequest, ServedBody, ServedResponse, StallPolicy, UploadedFile,
};
use turbollm_engine_llama::api::{
    Placement, TL_GPU_BACKEND_AUTO, TL_GPU_BACKEND_VULKAN, TL_KV_ALLOC_DEFAULT, TL_KV_ALLOC_FULL,
    TL_MODE_AUTO, TL_MODE_CPU, TL_MODE_GPU, TL_MODE_HYBRID,
};
use turbollm_engine_llama::{ENGINE_LOG_FILE, ENGINE_THREAD_NAME, LlamaModel};
use turbollm_platform::HostFacts;

use support::fake_llama::{FAKE_LIBRARY_FILE, FakeLlama, reply_events};
use support::gguf::model_trained_at;
use support::*;

const SERVE_THREAD: &str = "turbollm-llama-serve";

fn open(
    fake: &Arc<FakeLlama>,
    spec: &turbollm_engine::LoadSpec,
) -> Result<(LlamaModel, ModelInfo), EngineError> {
    backend(fake).open(spec, &control())
}

fn open_info(fake: &Arc<FakeLlama>, spec: &turbollm_engine::LoadSpec) -> ModelInfo {
    open(fake, spec).unwrap_or_else(|e| panic!("{e}")).1
}

fn tiny() -> &'static Path {
    Path::new(MODEL)
}

fn strings(args: &[&str]) -> Vec<String> {
    args.iter().map(|arg| (*arg).to_owned()).collect()
}

// --- Loading ---

#[test]
fn a_default_load_opens_the_absolute_model_path_at_4096_tokens_and_leaves_the_rest_to_llama_cpp() {
    let fake = FakeLlama::new();

    let (model, _info) = open(&fake, &default_spec(tiny())).unwrap();

    let opened = fake.last_open();
    assert_eq!(opened.model_path, absolute(MODEL));
    assert_eq!(opened.args, strings(&["-c", "4096"]));
    assert_eq!(
        opened.placement,
        Placement {
            mode: TL_MODE_AUTO,
            gpu_backend: TL_GPU_BACKEND_AUTO,
            gpu_layers: -1,
            kv_alloc: TL_KV_ALLOC_DEFAULT,
        }
    );
    assert_eq!(opened.log_path, None, "the cache dir does not exist");
    model.close();
}

#[test]
fn a_model_trained_on_fewer_tokens_opens_at_its_trained_context() {
    let dir = tempfile::tempdir().unwrap();
    let model = model_trained_at(dir.path(), "short.gguf", 2048);

    let fake = FakeLlama::new();
    let _ = open(&fake, &default_spec(&model)).unwrap();

    assert_eq!(fake.last_open().args, strings(&["-c", "2048"]));
}

#[test]
fn an_explicit_context_size_is_kept_even_above_the_trained_context() {
    let dir = tempfile::tempdir().unwrap();
    let model = model_trained_at(dir.path(), "short.gguf", 2048);
    let fake = FakeLlama::new();

    let _ = open(&fake, &spec(&model, Some(8192), 4, Backend::Auto)).unwrap();

    assert_eq!(fake.last_open().args, strings(&["-c", "8192"]));
}

#[tokio::test]
async fn a_thread_count_is_passed_only_when_the_load_asks_for_one() {
    let fake = FakeLlama::new();
    let manager = manager_over(&fake);

    let claim = manager.claim_load(target(Some(6))).unwrap();
    claim.run().await.unwrap();
    let asked = fake.last_open().args;
    manager.unload().await.unwrap();
    load(&manager).await;
    let unasked = fake.last_open().args;

    assert_eq!(asked, strings(&["-c", "4096", "-t", "6"]));
    assert_eq!(unasked, strings(&["-c", "4096"]));
}

#[test]
fn the_llama_settings_become_options_and_a_placement_and_the_callers_own_options_come_last() {
    let fake = FakeLlama::new();
    let mut load = default_spec(tiny());
    load.llama = LlamaSettings {
        mode: LlamaMode::Gpu,
        gpu_api: LlamaGpuApi::Vulkan,
        gpu_layers: Some(12),
        kv_allocation: KvAllocation::Full,
        kv_type_k: KvCacheType::Q8_0,
        kv_type_v: KvCacheType::Q8_0,
        flash_attention: FlashAttention::Off,
        batch_size: Some(256),
        repack: false,
        draft_model: Some("drafts/d.gguf".into()),
        draft_max: Some(6),
        args: strings(&["--min-p", "0.1", "-c", "2048"]),
    };

    let _ = open(&fake, &load).unwrap();

    let opened = fake.last_open();
    assert_eq!(
        opened.args,
        strings(&[
            "-c",
            "4096",
            "-ctk",
            "q8_0",
            "-ctv",
            "q8_0",
            "-fa",
            "off",
            "-ub",
            "256",
            "--no-repack",
            "-md",
            &absolute("drafts/d.gguf"),
            "--spec-draft-n-max",
            "6",
            "--min-p",
            "0.1",
            "-c",
            "2048",
        ])
    );
    assert_eq!(
        opened.placement,
        Placement {
            mode: TL_MODE_GPU,
            gpu_backend: TL_GPU_BACKEND_VULKAN,
            gpu_layers: 12,
            kv_alloc: TL_KV_ALLOC_FULL,
        }
    );
}

#[test]
fn a_draft_without_a_size_proposes_four_tokens_a_step() {
    let fake = FakeLlama::new();
    let mut load = default_spec(tiny());
    load.llama.draft_model = Some("/d.gguf".into());

    let _ = open(&fake, &load).unwrap();

    assert_eq!(
        fake.last_open().args,
        strings(&["-c", "4096", "-md", "/d.gguf", "--spec-draft-n-max", "4"])
    );
}

#[test]
fn with_the_mode_on_auto_the_backend_picks_the_cpu_or_the_gpu() {
    let fake = FakeLlama::new();

    let _ = open(&fake, &spec(tiny(), None, 4, Backend::Cpu)).unwrap();
    let cpu = fake.last_open().placement.mode;
    let _ = open(&fake, &spec(tiny(), None, 4, Backend::Gpu)).unwrap();
    let gpu = fake.last_open().placement.mode;
    let mut hybrid = spec(tiny(), None, 4, Backend::Gpu);
    hybrid.llama.mode = LlamaMode::Hybrid;
    let _ = open(&fake, &hybrid).unwrap();

    assert_eq!(cpu, TL_MODE_CPU);
    assert_eq!(gpu, TL_MODE_GPU);
    assert_eq!(
        fake.last_open().placement.mode,
        TL_MODE_HYBRID,
        "a chosen mode outranks the backend"
    );
}

#[test]
fn llama_cpps_log_goes_to_a_file_in_an_existing_cache_dir() {
    let fake = FakeLlama::new();
    let cache = tempfile::tempdir().unwrap();
    let mut load = default_spec(tiny());
    load.cache_dir = cache.path().to_path_buf();

    let _ = open(&fake, &load).unwrap();

    let expected = cache.path().join(ENGINE_LOG_FILE);
    assert_eq!(
        fake.last_open().log_path,
        Some(expected.to_string_lossy().into_owned())
    );
}

#[test]
fn a_model_reports_the_context_llama_server_gives_each_request_the_trained_context_and_its_notes() {
    let fake = FakeLlama::new();
    {
        let mut script = fake.script();
        script.n_ctx = 3000;
        script.n_ctx_train = 8192;
        script.notes =
            "No GPU llama.cpp can use was found; running on the CPU.\nsecond note\n".to_owned();
    }

    let info = open_info(&fake, &default_spec(tiny()));

    assert_eq!(
        info,
        ModelInfo {
            context_size: 3000,
            trained_context: Some(8192),
            backend: Backend::Cpu,
            notes: strings(&[
                "No GPU llama.cpp can use was found; running on the CPU.",
                "second note"
            ]),
        }
    );
}

#[test]
fn the_hybrid_and_the_gpu_report_the_gpu() {
    for mode in [TL_MODE_HYBRID, TL_MODE_GPU] {
        let fake = FakeLlama::new();
        fake.script().mode = mode;
        assert_eq!(
            open_info(&fake, &default_spec(tiny())).backend,
            Backend::Gpu
        );
    }
}

#[test]
fn a_model_llama_cpp_cannot_open_fails_as_model_load_failed_with_its_reason() {
    let fake = FakeLlama::new();
    fake.script().open_failure =
        Some("llama.cpp refused the options: --rpc runs remote work".to_owned());

    let failure = open(&fake, &default_spec(tiny())).err();

    assert_eq!(
        failure,
        Some(EngineError::ModelLoadFailed(
            "llama.cpp could not load the model: llama.cpp refused the options: --rpc runs remote work"
                .to_owned()
        ))
    );
    assert_eq!(fake.live(), (0, 0));
}

#[test]
fn an_engine_whose_library_cannot_load_is_unavailable_and_opens_nothing() {
    let fake = FakeLlama::new();
    let unavailable = EngineError::EngineUnavailable {
        engine: turbollm_engine::EngineId::new(turbollm_engine::EngineId::LLAMA_CPP_CPU),
        kind: EngineKind::LlamaCpp,
        reason: "no library".to_owned(),
    };
    fake.script().library_failure = Some(unavailable.clone());

    let failure = open(&fake, &default_spec(tiny())).err();

    assert_eq!(failure, Some(unavailable));
    assert!(fake.record().opens.is_empty());
}

#[test]
fn the_library_opens_and_initialises_once_per_backend_and_its_file_is_logged_once() {
    let fake = FakeLlama::new();
    let (backend, log) = logged_backend(&fake);

    for _ in 0..2 {
        let (model, _) = backend.open(&default_spec(tiny()), &control()).unwrap();
        model.close();
    }

    let record = fake.record();
    assert_eq!((record.library_opens, record.backend_inits), (1, 1));
    let loaded = format!("llama.cpp loaded {FAKE_LIBRARY_FILE}");
    let lines = log.lock().unwrap();
    assert_eq!(lines.iter().filter(|line| **line == loaded).count(), 1);
}

#[test]
fn load_progress_reaches_the_load_control() {
    let fake = FakeLlama::new();
    fake.script().load_progress = vec![0.25, 1.0];
    let reported = Arc::new(AtomicU32::new(0));
    let seen = Arc::clone(&reported);
    let ctl = LoadControl {
        progress: Arc::new(move |progress| seen.store(progress.to_bits(), Ordering::SeqCst)),
        abort: AbortSignal::new(),
    };

    let _ = backend(&fake).open(&default_spec(tiny()), &ctl).unwrap();

    assert_eq!(f32::from_bits(reported.load(Ordering::SeqCst)), 1.0);
}

#[test]
fn a_load_aborted_while_llama_cpp_loads_closes_the_server_it_opened() {
    let fake = FakeLlama::new();
    fake.script().load_progress = vec![0.5];
    let abort = AbortSignal::new();
    let raise = abort.clone();
    let ctl = LoadControl {
        progress: Arc::new(move |_| raise.abort()),
        abort,
    };

    let failure = backend(&fake).open(&default_spec(tiny()), &ctl).err();

    assert_eq!(
        failure,
        Some(EngineError::ModelLoadFailed(
            "The load was cancelled.".to_owned()
        ))
    );
    assert_eq!(fake.live(), (0, 0));
}

#[test]
fn the_backend_is_watched_for_stalls_runs_on_the_llama_thread_and_runs_on_this_cpu() {
    let backend = backend(&FakeLlama::new());

    assert_eq!(backend.stall_policy(), StallPolicy::Watch);
    assert_eq!(backend.thread_name(), ENGINE_THREAD_NAME);
    assert_eq!(backend.probe(&HostFacts::detect()), None);
}

#[tokio::test]
async fn the_server_opens_and_closes_on_the_engines_own_thread() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    manager.unload().await.unwrap();

    assert_eq!(fake.last_open().thread, ENGINE_THREAD_NAME);
    assert_eq!(fake.record().closes, [ENGINE_THREAD_NAME]);
    assert_eq!(fake.live(), (0, 0));
}

// --- A typed reply, read from llama-server's chat stream ---

#[tokio::test]
async fn a_reply_streams_the_prefills_progress_then_prefilled_reasoning_text_and_done_with_the_servers_timings()
 {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    let events = reply(&manager, question()).await.unwrap();

    assert_eq!(
        events,
        [
            EngineEvent::PrefillProgress {
                processed: 6,
                cached: 2,
                total: 12,
                elapsed_ms: 3.0
            },
            EngineEvent::PrefillProgress {
                processed: 12,
                cached: 2,
                total: 12,
                elapsed_ms: 5.5
            },
            EngineEvent::Prefilled {
                prompt_tokens: 12,
                prompt_ms: 5.5
            },
            EngineEvent::Reasoning("Thinking.".to_owned()),
            EngineEvent::Text("Hel".to_owned()),
            EngineEvent::Text("lo.".to_owned()),
            EngineEvent::Done {
                reason: FinishReason::Stop,
                prompt_tokens: 12,
                completion_tokens: 3,
                prompt_ms: 5.5,
                gen_ms: 30.0,
            },
        ]
    );
    let [chat] = fake.requests_to("/v1/chat/completions").try_into().unwrap();
    assert_eq!(chat.thread, ENGINE_THREAD_NAME);
    // The engine thread frees a typed reply's response once it returns, just after the last event.
    eventually("the reply's response to be freed", || fake.live() == (1, 0)).await;
}

#[tokio::test]
async fn a_reply_with_a_draft_reports_what_the_draft_proposed_just_before_done() {
    let fake = FakeLlama::new();
    fake.script().chat_events = vec![
        json!({"choices": [{"index": 0, "delta": {"content": "Hi"}}]}),
        json!({
            "choices": [{"index": 0, "delta": {}, "finish_reason": "length"}],
            "timings": {"cache_n": 0, "prompt_n": 4, "prompt_ms": 1.0, "predicted_n": 8,
                        "predicted_ms": 9.0, "draft_n": 12, "draft_n_accepted": 5}
        }),
    ];
    let manager = loaded(&fake).await;

    let events = reply(&manager, question()).await.unwrap();

    assert_eq!(
        events,
        [
            EngineEvent::Prefilled {
                prompt_tokens: 0,
                prompt_ms: 0.0
            },
            EngineEvent::Text("Hi".to_owned()),
            EngineEvent::Drafted {
                proposed: 12,
                accepted: 5
            },
            EngineEvent::Done {
                reason: FinishReason::Length,
                prompt_tokens: 4,
                completion_tokens: 8,
                prompt_ms: 1.0,
                gen_ms: 9.0,
            },
        ]
    );
}

#[tokio::test]
async fn the_request_carries_the_messages_the_thinking_switch_the_template_kwargs_and_only_the_sampling_set()
 {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;
    let mut params = GenerationParams {
        temperature: Some(0.2),
        max_tokens: Some(64),
        enable_thinking: true,
        ..GenerationParams::default()
    };
    params
        .template_kwargs
        .insert("reasoning_effort".to_owned(), "\"low\"".to_owned());

    reply(&manager, asking(params)).await.unwrap();

    let [chat] = fake.requests_to("/v1/chat/completions").try_into().unwrap();
    let body = chat.json();
    assert_eq!(
        body["messages"],
        json!([{"role": "user", "content": "Hello?"}])
    );
    assert_eq!(body["stream"], true);
    assert_eq!(body["temperature"], json!(0.2f32));
    assert_eq!(body["max_tokens"], 64);
    for unset in ["top_p", "top_k", "seed", "min_p"] {
        assert!(body.get(unset).is_none(), "{unset} was sent");
    }
    assert_eq!(
        body["chat_template_kwargs"],
        json!({"enable_thinking": true, "reasoning_effort": "low"})
    );
    assert!(
        chat.headers
            .unwrap()
            .contains("Content-Type: application/json")
    );
}

#[tokio::test]
async fn a_prompt_llama_server_says_does_not_fit_is_context_length_exceeded() {
    let fake = FakeLlama::new();
    {
        let mut script = fake.script();
        script.chat_status = 400;
        script.chat_error = json!({"error": {"code": 400, "type": "exceed_context_size_error",
            "message": "request (5000 tokens) exceeds the available context size (4096 tokens)"}});
    }
    let manager = loaded(&fake).await;

    let failure = reply(&manager, question()).await.err();

    assert_eq!(
        failure,
        Some(EngineError::ContextLengthExceeded(
            "request (5000 tokens) exceeds the available context size (4096 tokens)".to_owned()
        ))
    );
    // The engine thread frees a typed reply's response once it returns, just after the last event.
    eventually("the reply's response to be freed", || fake.live() == (1, 0)).await;
}

#[tokio::test]
async fn a_server_failure_is_an_engine_failure_with_the_servers_message() {
    let fake = FakeLlama::new();
    {
        let mut script = fake.script();
        script.chat_status = 500;
        script.chat_error =
            json!({"error": {"code": 500, "type": "server_error", "message": "decode failed"}});
    }
    let manager = loaded(&fake).await;

    let failure = reply(&manager, question()).await.err();

    assert_eq!(
        failure,
        Some(EngineError::EngineFailure("decode failed".to_owned()))
    );
}

#[tokio::test]
async fn an_error_inside_the_stream_ends_the_reply_with_it() {
    let fake = FakeLlama::new();
    fake.script().chat_events = vec![
        json!({"choices": [{"index": 0, "delta": {"content": "Hi"}}]}),
        json!({"error": {"code": 500, "type": "server_error", "message": "out of memory"}}),
    ];
    let manager = loaded(&fake).await;

    let failure = reply(&manager, question()).await.err();

    assert_eq!(
        failure,
        Some(EngineError::EngineFailure("out of memory".to_owned()))
    );
}

#[tokio::test]
async fn a_stream_that_ends_without_a_finish_reason_is_an_engine_failure() {
    let fake = FakeLlama::new();
    fake.script().chat_events =
        vec![json!({"choices": [{"index": 0, "delta": {"content": "Hi"}}]})];
    let manager = loaded(&fake).await;

    let failure = reply(&manager, question()).await.err();

    assert!(
        matches!(&failure, Some(EngineError::EngineFailure(message)) if message.contains("without a finish reason")),
        "{failure:?}"
    );
}

#[tokio::test]
async fn cancelling_a_reply_stops_its_request_promptly_frees_it_and_the_next_reply_works() {
    let fake = FakeLlama::new();
    fake.script().chat_hangs = true;
    let manager = loaded(&fake).await;
    let mut generation = manager.generate(question()).await.unwrap();
    let first = generation.next().await.unwrap();
    assert!(
        matches!(first, Some(EngineEvent::PrefillProgress { .. })),
        "{first:?}"
    );

    generation.cancel();
    let ended = tokio::time::timeout(PROMPT_LIMIT, every_event(&mut generation))
        .await
        .unwrap();
    fake.script().chat_hangs = false;
    let next = reply(&manager, question()).await.unwrap();

    assert_eq!(
        ended.err(),
        Some(EngineError::Cancelled(REPLY_CANCELLED.to_owned()))
    );
    assert!(matches!(next.last(), Some(EngineEvent::Done { .. })));
    // The engine thread frees a typed reply's response once it returns, just after the last event.
    eventually("the reply's response to be freed", || fake.live() == (1, 0)).await;
}

#[tokio::test]
async fn a_reader_that_goes_away_stops_the_request() {
    let fake = FakeLlama::new();
    fake.script().chat_hangs = true;
    let manager = loaded(&fake).await;
    let mut generation = manager.generate(question()).await.unwrap();
    generation.next().await.unwrap();

    drop(generation);

    eventually("the request to be freed", || fake.live() == (1, 0)).await;
    fake.script().chat_hangs = false;
    assert!(reply(&manager, question()).await.is_ok());
}

#[tokio::test]
async fn a_request_that_panics_ends_as_an_engine_failure_and_the_model_still_serves_and_frees() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;
    fake.script().panic_in_request = Some("the fake handler broke");

    let failure = reply(&manager, question()).await.err();
    let next = reply(&manager, question()).await.unwrap();
    manager.unload().await.unwrap();

    assert_eq!(
        failure,
        Some(EngineError::EngineFailure(
            "the fake handler broke".to_owned()
        ))
    );
    assert!(matches!(next.last(), Some(EngineEvent::Done { .. })));
    assert_eq!(fake.live(), (0, 0));
}

#[tokio::test]
async fn generating_with_nothing_loaded_is_model_not_loaded() {
    let manager = manager_over(&FakeLlama::new());

    let failure = manager.generate(question()).await.err();

    assert_eq!(
        failure,
        Some(EngineError::ModelNotLoaded(MODEL_NOT_LOADED.to_owned()))
    );
}

// --- Requests passed through to llama-server ---

fn post(path: &str, body: Value) -> ServeRequest {
    ServeRequest {
        method: "POST".to_owned(),
        path: path.to_owned(),
        headers: vec![("Content-Type".to_owned(), "application/json".to_owned())],
        body: body.to_string().into_bytes(),
        ..ServeRequest::default()
    }
}

fn full_body(response: ServedResponse) -> Vec<u8> {
    match response.body {
        ServedBody::Full(body) => body,
        ServedBody::Stream(_) => panic!("a stream where a full body was expected"),
    }
}

/// Every chunk of a streamed response, read off the async runtime like a host does.
async fn every_chunk(response: ServedResponse) -> Result<Vec<u8>, EngineError> {
    let ServedBody::Stream(mut chunks) = response.body else {
        panic!("a full body where a stream was expected");
    };
    tokio::task::spawn_blocking(move || {
        let mut all = Vec::new();
        while let Some(chunk) = chunks.next_chunk()? {
            all.extend_from_slice(&chunk);
        }
        Ok(all)
    })
    .await
    .unwrap()
}

#[tokio::test]
async fn a_request_reaches_llama_server_whole_and_its_response_comes_back_whole() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;
    let request = ServeRequest {
        method: "post".to_owned(),
        path: "/tokenize".to_owned(),
        query: Some("with_pieces=true".to_owned()),
        headers: vec![("Authorization".to_owned(), "Bearer x".to_owned())],
        body: br#"{"content":"Hi"}"#.to_vec(),
        files: vec![UploadedFile {
            field: "file".to_owned(),
            filename: "a.png".to_owned(),
            content_type: "image/png".to_owned(),
            data: vec![1, 2, 3],
        }],
    };

    let response = manager.serve(request, CancelFlag::new()).await.unwrap();

    assert_eq!(response.status, 200);
    assert_eq!(response.content_type, "application/json; charset=utf-8");
    assert_eq!(response.headers, [("X-Fake".to_owned(), "yes".to_owned())]);
    assert_eq!(full_body(response), br#"{"tokens":[1,2,3]}"#);
    let [seen] = fake.requests_to("/tokenize").try_into().unwrap();
    assert_eq!(seen.method, "POST");
    assert_eq!(seen.query.as_deref(), Some("with_pieces=true"));
    assert_eq!(seen.headers.as_deref(), Some("Authorization: Bearer x\n"));
    assert_eq!(seen.body, br#"{"content":"Hi"}"#);
    assert_eq!(
        seen.files,
        [(
            "file".into(),
            "a.png".into(),
            "image/png".into(),
            vec![1, 2, 3]
        )]
    );
    assert_eq!(seen.thread, SERVE_THREAD);
    assert_eq!(
        fake.live(),
        (1, 0),
        "a full body is read and its response freed at once"
    );
}

#[tokio::test]
async fn a_streamed_response_comes_back_chunk_by_chunk_as_llama_server_wrote_it() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    let response = manager
        .serve(
            post("/v1/chat/completions", json!({"stream": true})),
            CancelFlag::new(),
        )
        .await
        .unwrap();

    assert_eq!(response.status, 200);
    assert_eq!(response.content_type, "text/event-stream");
    let body = String::from_utf8(every_chunk(response).await.unwrap()).unwrap();
    let expected: String = reply_events()
        .iter()
        .map(|event| format!("data: {event}\n\n"))
        .chain(["data: [DONE]\n\n".to_owned()])
        .collect();
    assert_eq!(body, expected);
    assert_eq!(fake.live(), (1, 0));
}

#[tokio::test]
async fn llama_servers_own_refusals_pass_through_with_their_status() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    let response = manager
        .serve(post("/nope", json!({})), CancelFlag::new())
        .await
        .unwrap();

    assert_eq!(response.status, 404);
    let body: Value = serde_json::from_slice(&full_body(response)).unwrap();
    assert_eq!(body["error"]["type"], "not_found_error");
}

#[tokio::test]
async fn serving_with_nothing_loaded_is_model_not_loaded() {
    let manager = manager_over(&FakeLlama::new());

    let failure = manager
        .serve(post("/tokenize", json!({})), CancelFlag::new())
        .await
        .err();

    assert_eq!(
        failure,
        Some(EngineError::ModelNotLoaded(MODEL_NOT_LOADED.to_owned()))
    );
}

#[tokio::test]
async fn requests_are_served_while_a_typed_reply_runs_because_llama_server_schedules_its_own_slots()
{
    let fake = FakeLlama::new();
    fake.script().chat_hangs = true;
    let manager = loaded(&fake).await;
    let mut generation = manager.generate(question()).await.unwrap();
    generation.next().await.unwrap();

    let tokenized = tokio::time::timeout(
        PROMPT_LIMIT,
        manager.serve(
            post("/tokenize", json!({"content": "Hi"})),
            CancelFlag::new(),
        ),
    )
    .await
    .expect("the request did not wait for the reply");

    assert_eq!(tokenized.unwrap().status, 200);
    generation.cancel();
    let _ = every_event(&mut generation).await;
}

#[tokio::test]
async fn cancelling_a_request_stops_its_handler_and_frees_its_response() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;
    let cancel = CancelFlag::new();
    let raise = cancel.clone();
    let waiting = tokio::spawn({
        let manager = manager.clone();
        async move { manager.serve(post("/hang", json!({})), cancel).await }
    });
    eventually("the handler to start", || {
        !fake.requests_to("/hang").is_empty()
    })
    .await;

    raise.cancel();
    let answered = tokio::time::timeout(PROMPT_LIMIT, waiting)
        .await
        .unwrap()
        .unwrap();

    assert_eq!(answered.unwrap().status, 200);
    assert_eq!(fake.live(), (1, 0));
}

#[tokio::test]
async fn a_request_whose_caller_stops_waiting_is_cancelled() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    let gave_up = tokio::time::timeout(
        Duration::from_millis(50),
        manager.serve(post("/hang", json!({})), CancelFlag::new()),
    )
    .await;

    assert!(gave_up.is_err());
    eventually("the abandoned request to be freed", || {
        fake.live() == (1, 0)
    })
    .await;
}

#[tokio::test]
async fn dropping_a_stream_part_way_cancels_and_frees_it() {
    let fake = FakeLlama::new();
    fake.script().chat_hangs = true;
    let manager = loaded(&fake).await;
    let response = manager
        .serve(
            post("/v1/chat/completions", json!({"stream": true})),
            CancelFlag::new(),
        )
        .await
        .unwrap();

    drop(response);

    assert_eq!(fake.live(), (1, 0));
}

#[tokio::test]
async fn unloading_ends_a_stream_being_read_and_frees_every_response_before_the_server() {
    let fake = FakeLlama::new();
    fake.script().chat_hangs = true;
    let manager = loaded(&fake).await;
    let response = manager
        .serve(
            post("/v1/chat/completions", json!({"stream": true})),
            CancelFlag::new(),
        )
        .await
        .unwrap();
    let reading = tokio::spawn(every_chunk(response));

    let started = Instant::now();
    manager.unload().await.unwrap();
    let read = tokio::time::timeout(PROMPT_LIMIT, reading)
        .await
        .unwrap()
        .unwrap();

    assert!(started.elapsed() < PROMPT_LIMIT);
    assert!(read.is_ok(), "the stream ends where it was: {read:?}");
    let record = fake.record();
    assert_eq!((record.live_servers, record.live_responses), (0, 0));
    assert!(!record.closed_under_a_response);
}

#[tokio::test]
async fn unloading_waits_for_a_handler_still_running_and_later_requests_are_refused() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;
    let waiting = tokio::spawn({
        let manager = manager.clone();
        async move {
            manager
                .serve(post("/hang", json!({})), CancelFlag::new())
                .await
        }
    });
    eventually("the handler to start", || {
        !fake.requests_to("/hang").is_empty()
    })
    .await;

    manager.unload().await.unwrap();
    let answered = tokio::time::timeout(PROMPT_LIMIT, waiting)
        .await
        .unwrap()
        .unwrap();
    let later = manager
        .serve(post("/tokenize", json!({})), CancelFlag::new())
        .await
        .err();

    assert!(answered.is_ok(), "{answered:?}");
    assert_eq!(
        later,
        Some(EngineError::ModelNotLoaded(MODEL_NOT_LOADED.to_owned()))
    );
    let record = fake.record();
    assert_eq!((record.live_servers, record.live_responses), (0, 0));
    assert!(!record.closed_under_a_response);
}

#[tokio::test]
async fn a_model_can_be_loaded_again_after_unload_and_shutdown_closes_it() {
    let fake = FakeLlama::new();
    let manager = loaded(&fake).await;

    manager.unload().await.unwrap();
    load(&manager).await;
    let served = manager
        .serve(post("/tokenize", json!({})), CancelFlag::new())
        .await
        .unwrap();
    manager.shutdown().await;

    assert_eq!(served.status, 200);
    assert_eq!(fake.record().opens.len(), 2);
    assert_eq!(fake.live(), (0, 0));
}
