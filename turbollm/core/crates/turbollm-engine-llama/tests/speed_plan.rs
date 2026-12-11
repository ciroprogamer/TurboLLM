//! The in-app engine's speed as a client sees it, for comparing with llama-server built from the
//! same llama.cpp tree: a plan of requests is run on the in-app engine and each one's wall time and
//! llama-server timings are written out. The same plan sent to llama-server over HTTP gives the
//! other side. Runs only when `TURBOLLM_BENCH_PLAN` names a plan and `TURBOLLM_BENCH_OUT` a result
//! file, with `TURBOLLM_LLAMA_LIB_DIR` naming the host build (`cargo xtask build-llama --host`);
//! skips otherwise, on CI too.
//!
//! A plan is JSON: `{"model": "<gguf>", "context": 4096, "args": ["<llama-server option>", ...],
//! "requests": [{"label": "...", "path": "/v1/chat/completions", "body": {...}}, ...]}`. Requests run
//! in order, one at a time. The result is `[{"label", "status", "wall_ms", "timings", "usage"}, ...]`.

#[path = "support/llama_manager.rs"]
mod llama_manager;

use std::path::PathBuf;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use turbollm_engine::{
    Backend, CancelFlag, EngineId, LlamaSettings, LoadTarget, ModelFormat, ModelRef, ServeRequest,
    ServedBody,
};
use turbollm_engine_llama::LlamaBackend;

use llama_manager::manager_over;

const LOAD_STALL: Duration = Duration::from_secs(300);

#[test]
fn a_speed_plan_runs_on_the_in_app_engine() {
    let (Some(plan), Some(out), Some(library_dir)) = (
        env_path("TURBOLLM_BENCH_PLAN"),
        env_path("TURBOLLM_BENCH_OUT"),
        env_path("TURBOLLM_LLAMA_LIB_DIR"),
    ) else {
        println!(
            "skipped: TURBOLLM_BENCH_PLAN, TURBOLLM_BENCH_OUT and TURBOLLM_LLAMA_LIB_DIR are not all set"
        );
        return;
    };
    let plan: Value = serde_json::from_slice(&std::fs::read(&plan).expect("the plan is readable"))
        .expect("the plan is JSON");
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .expect("a runtime");

    let results = runtime.block_on(async {
        let manager = manager_over(
            LlamaBackend::new(Some(library_dir)),
            LOAD_STALL,
            std::env::temp_dir(),
        );
        manager
            .claim_load(target(&plan))
            .expect("nothing else is loading")
            .run()
            .await
            .expect("the model loads");
        let mut results = Vec::new();
        for request in plan["requests"].as_array().expect("the plan has requests") {
            results.push(timed(&manager, request).await);
        }
        manager.shutdown().await;
        results
    });

    std::fs::write(&out, serde_json::to_vec_pretty(&results).unwrap())
        .expect("the result is written");
    println!("{} requests timed into {}", results.len(), out.display());
}

fn target(plan: &Value) -> LoadTarget {
    let model = PathBuf::from(plan["model"].as_str().expect("the plan names a model"));
    let args = plan["args"]
        .as_array()
        .map(|args| {
            args.iter()
                .filter_map(|arg| arg.as_str().map(str::to_owned))
                .collect()
        })
        .unwrap_or_default();
    LoadTarget {
        model_ref: ModelRef::File(model.to_string_lossy().into_owned()),
        id: "speed-plan".to_owned(),
        format: ModelFormat::Gguf,
        engine: EngineId::new(EngineId::LLAMA_CPP_CPU),
        path: model,
        context_size: plan["context"].as_u64().map(|context| context as u32),
        threads: None,
        backend: Backend::Auto,
        llama: LlamaSettings {
            args,
            ..LlamaSettings::default()
        },
    }
}

/// One request, timed from the call to its last byte, as the SDK would relay it.
async fn timed(manager: &turbollm_engine::EngineManager, request: &Value) -> Value {
    let served = ServeRequest {
        method: "POST".to_owned(),
        path: request["path"]
            .as_str()
            .unwrap_or("/v1/chat/completions")
            .to_owned(),
        headers: vec![("Content-Type".to_owned(), "application/json".to_owned())],
        body: request["body"].to_string().into_bytes(),
        ..ServeRequest::default()
    };
    let started = Instant::now();
    let response = manager
        .serve(served, CancelFlag::new())
        .await
        .expect("the request is served");
    let status = response.status;
    let bytes = match response.body {
        ServedBody::Full(bytes) => bytes,
        ServedBody::Stream(mut chunks) => tokio::task::spawn_blocking(move || {
            let mut all = Vec::new();
            while let Some(chunk) = chunks.next_chunk().expect("the stream reads") {
                all.extend_from_slice(&chunk);
            }
            all
        })
        .await
        .unwrap(),
    };
    let wall_ms = started.elapsed().as_secs_f64() * 1000.0;
    let body = serde_json::from_slice(&bytes).unwrap_or_else(|_| last_event_with_timings(&bytes));
    json!({
        "label": request["label"],
        "status": status,
        "wall_ms": wall_ms,
        "timings": body["timings"],
        "usage": body["usage"],
    })
}

/// A streamed reply's timings come in its last server-sent event that carries them.
fn last_event_with_timings(bytes: &[u8]) -> Value {
    String::from_utf8_lossy(bytes)
        .lines()
        .rev()
        .filter_map(|line| line.strip_prefix("data: "))
        .filter_map(|data| serde_json::from_str::<Value>(data).ok())
        .find(|event| !event["timings"].is_null())
        .unwrap_or(Value::Null)
}

fn env_path(name: &str) -> Option<PathBuf> {
    std::env::var_os(name)
        .filter(|value| !value.is_empty())
        .map(PathBuf::from)
}
