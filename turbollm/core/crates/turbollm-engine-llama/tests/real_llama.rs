//! The llama engine on the real engine library and real models, driven through the manager and the
//! in-process engine as a host drives it (arch 9, "Rust integration, real natives"): typed replies,
//! llama-server's own API passed through, cancels, unloads and the stall watch.
//! Needs a host build (`cargo xtask build-llama --host`): `TURBOLLM_LLAMA_LIB_DIR` names its folder
//! and `TURBOLLM_TEST_GGUF` a small chat model with tool calling (Qwen3-0.6B). Without them the
//! tests skip, except on CI, where they fail. The draft tests also need
//! `TURBOLLM_TEST_DRAFT_TARGET_GGUF` (LFM3-1.7B) and `TURBOLLM_TEST_DRAFT_GGUF` (its DSpark draft),
//! and skip without them, on CI too. The spoken-reply test needs `TURBOLLM_TEST_AUDIO_GGUF`
//! (LFM3-Audio-2B) and `TURBOLLM_TEST_AUDIO_MMPROJ` (its projector), and the image test
//! `TURBOLLM_TEST_VISION_GGUF` (SmolVLM-256M-Instruct) and `TURBOLLM_TEST_VISION_MMPROJ` (its
//! projector); each skips the same way.

#[path = "support/llama_manager.rs"]
mod llama_manager;
#[path = "support/native_host.rs"]
mod native_host;

use std::ffi::c_void;
use std::panic::{self, AssertUnwindSafe};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use libloading::Library;
use serde_json::{Value, json};
use turbollm_engine::{
    Backend, CancelFlag, ChatMessage, EngineError, EngineEvent, EngineId, EngineManager,
    FinishReason, GenerateRequest, Generation, GenerationParams, LlamaSettings, LoadTarget,
    LoadedModelInfo, MessageContent, ModelFormat, ModelRef, Role, ServeRequest, ServedBody,
    ServedResponse, ServedSocket, SocketMessage,
};
use turbollm_engine_llama::api::{
    Chunk, Head, LlamaApi, LlamaCalls, OpenRequest, ProgressFn, RawRequest, Response, Server,
};
use turbollm_engine_llama::variant::{self, Variant};
use turbollm_engine_llama::{LlamaBackend, LoadedLibrary};
use turbollm_platform::library_file_name;

use llama_manager::manager_over;
use native_host::{NativeTestEnv, take_turn};

const LOAD_STALL: Duration = Duration::from_secs(120);
const SHORT_STALL: Duration = Duration::from_secs(1);
/// Longer than `SHORT_STALL`, so a load whose progress goes quiet this long is a stalled load.
const PROGRESS_SILENCE: Duration = Duration::from_secs(3);
const STALLED_LOAD: &str = "llama.cpp could not load the model: no load progress for 1 s";
const CANCEL_AFTER: Duration = Duration::from_millis(200);
/// llama-server stops a request between decodes and polls its client once a second: a cancel or an
/// unload waits for the batch being decoded, as it does in llama-server.
const STOP_LIMIT: Duration = Duration::from_secs(5);
/// An unload aborts the decode in progress (server-abort-on-close.patch), as the old engine did.
const UNLOAD_LIMIT: Duration = Duration::from_secs(2);
/// A whole batch of `LONG_PROMPT_SENTENCES`' prompt, on a slow CI machine.
const BATCH_LIMIT: Duration = Duration::from_secs(30);
const SHUTDOWN_LIMIT: Duration = Duration::from_secs(30);
const LOAD_UNLOAD_CYCLES: usize = 20;
const SMALL_CONTEXT: u32 = 512;
const GREEDY_PROMPT: &str = "Name three colours.";
const GREEDY_SEED: i64 = 42;
const GREEDY_MAX_TOKENS: u32 = 48;
/// About 3,000 tokens: far beyond `SMALL_CONTEXT`, and a prefill that outlasts `CANCEL_AFTER`.
const LONG_PROMPT_SENTENCES: usize = 300;

// --- Typed replies ---

#[test]
fn a_model_loads_at_4096_tokens_and_streams_progress_prefilled_text_then_done() {
    on_the_real_library(|host| async move {
        let manager = host.manager();

        let loaded = host.load(&manager, None).await.expect("the model loads");
        let reply = Reply::to(&manager, chat("Say hello.", capped(16))).await;

        assert_eq!(loaded.info.context_size, 4096);
        assert_eq!(loaded.info.trained_context, Some(40_960));
        assert_eq!(loaded.info.backend, Backend::Cpu);
        reply.assert_streamed_in_order();
        assert!(!reply.text().is_empty(), "the reply streamed no text");
        println!(
            "streamed: {:?}; notes {:?}",
            reply.text(),
            loaded.info.notes
        );
    });
}

/// Each run gets a fresh load, so neither reuses the other's cached prompt.
#[test]
fn two_greedy_runs_of_one_prompt_on_fresh_loads_give_identical_text() {
    on_the_real_library(|host| async move {
        let manager = host.manager();

        let first = host.greedy_reply_on_a_fresh_load(&manager).await;
        let second = host.greedy_reply_on_a_fresh_load(&manager).await;

        first.assert_streamed_in_order();
        assert_eq!(first.pieces(), second.pieces());
        println!("greedy: {:?}", first.text());
    });
}

#[test]
fn a_cancel_during_the_prefill_stops_it_and_the_engine_answers_the_next_reply() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let generation = manager
            .generate(chat(&long_prompt(), capped(16)))
            .await
            .expect("the gate is free");
        tokio::time::sleep(CANCEL_AFTER).await;

        let cancelled_at = Instant::now();
        generation.cancel();
        let cancelled = Reply::read(generation).await;
        let next = Reply::to(&manager, chat("Hi.", capped(1))).await;
        // The next reply waits for the batch the cancelled prefill was decoding, as in llama-server.
        let latency = cancelled_at.elapsed();

        assert!(
            matches!(cancelled.ending, Err(EngineError::Cancelled(_))),
            "{:?}",
            cancelled.ending
        );
        assert!(
            !cancelled.has_prefilled(),
            "the prefill ended before the cancel"
        );
        next.assert_streamed_in_order();
        assert!(
            latency < BATCH_LIMIT,
            "the next reply came {latency:?} after the cancel"
        );
        println!("cancel to the next reply: {latency:?}");
    });
}

#[test]
fn a_prompt_longer_than_the_context_is_context_length_exceeded() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, Some(SMALL_CONTEXT))
            .await
            .expect("the model loads");

        let reply = Reply::to(&manager, chat(&long_prompt(), capped(16))).await;

        match reply.ending {
            Err(EngineError::ContextLengthExceeded(reason)) => {
                println!("context exceeded: {reason}")
            }
            other => panic!("expected ContextLengthExceeded, got {other:?}"),
        }
    });
}

#[test]
fn a_reply_that_fills_the_context_ends_with_length() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, Some(128))
            .await
            .expect("the model loads");

        let reply = Reply::to(
            &manager,
            chat("Count from one to five hundred.", capped(1024)),
        )
        .await;

        assert!(
            matches!(
                reply.events.last(),
                Some(EngineEvent::Done {
                    reason: FinishReason::Length,
                    ..
                })
            ),
            "{:?} {:?}",
            reply.events.last(),
            reply.ending
        );
    });
}

// --- llama-server's API, passed through ---

#[test]
fn a_chat_completion_answers_with_llama_servers_own_json() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let (status, body) = serve_json(
            &manager,
            "/v1/chat/completions",
            json!({"messages": [{"role": "user", "content": "Say hi."}], "max_tokens": 32,
                   "temperature": 0, "chat_template_kwargs": {"enable_thinking": false}}),
        )
        .await;

        assert_eq!(status, 200, "{body}");
        assert_eq!(body["object"], "chat.completion");
        let content = body["choices"][0]["message"]["content"].as_str().unwrap();
        assert!(!content.is_empty());
        assert!(body["usage"]["completion_tokens"].as_u64().unwrap() > 0);
        assert!(body["timings"]["predicted_per_second"].as_f64().unwrap() > 0.0);
    });
}

#[test]
fn a_streamed_chat_completion_ends_with_done_and_carries_llama_servers_timings() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let response = serve(
            &manager,
            "POST",
            "/v1/chat/completions",
            json!({"messages": [{"role": "user", "content": "Say hi."}], "max_tokens": 16, "stream": true}),
        )
        .await;
        assert_eq!(response.status, 200);
        assert_eq!(response.content_type, "text/event-stream");
        let body = String::from_utf8(every_chunk(response).await.unwrap()).unwrap();

        assert!(body.trim_end().ends_with("data: [DONE]"), "{body}");
        assert!(body.contains("\"timings\""), "{body}");
    });
}

#[test]
fn a_tool_the_model_wants_to_call_comes_back_as_a_tool_call() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let (status, body) = serve_json(
            &manager,
            "/v1/chat/completions",
            json!({
                "messages": [{"role": "user", "content": "What is the weather in Paris?"}],
                "tools": [{"type": "function", "function": {
                    "name": "get_weather",
                    "description": "The weather in a city.",
                    "parameters": {"type": "object", "properties": {"city": {"type": "string"}},
                                   "required": ["city"]},
                }}],
                "temperature": 0, "max_tokens": 256,
                "chat_template_kwargs": {"enable_thinking": false},
            }),
        )
        .await;

        assert_eq!(status, 200, "{body}");
        let choice = &body["choices"][0];
        assert_eq!(choice["finish_reason"], "tool_calls", "{body}");
        let call = &choice["message"]["tool_calls"][0]["function"];
        assert_eq!(call["name"], "get_weather");
        let arguments: Value = serde_json::from_str(call["arguments"].as_str().unwrap()).unwrap();
        assert_eq!(arguments["city"], "Paris");
    });
}

#[test]
fn a_json_schema_constrains_the_reply() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let (status, body) = serve_json(
            &manager,
            "/v1/chat/completions",
            json!({
                "messages": [{"role": "user", "content": "Give a colour and a number."}],
                "response_format": {"type": "json_schema", "json_schema": {"schema": {
                    "type": "object",
                    "properties": {"colour": {"type": "string"}, "number": {"type": "integer"}},
                    "required": ["colour", "number"],
                }}},
                "temperature": 0, "max_tokens": 64,
                "chat_template_kwargs": {"enable_thinking": false},
            }),
        )
        .await;

        assert_eq!(status, 200, "{body}");
        let content = body["choices"][0]["message"]["content"].as_str().unwrap();
        let reply: Value =
            serde_json::from_str(content).unwrap_or_else(|e| panic!("{e}: {content}"));
        assert!(
            reply["colour"].is_string() && reply["number"].is_i64(),
            "{reply}"
        );
    });
}

/// A model loaded as llama-server loads one for embeddings answers `/v1/embeddings`: one vector a
/// text, all of the model's width, and different texts give different vectors.
#[test]
fn a_model_loaded_with_embedding_answers_embeddings() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        let mut target = host.target(None);
        target.llama.args = ["--embedding", "--pooling", "last"]
            .map(str::to_owned)
            .to_vec();
        host.load_target(&manager, target)
            .await
            .expect("the model loads for embeddings");

        let (status, body) = serve_json(
            &manager,
            "/v1/embeddings",
            json!({"input": ["A river runs to the sea.", "The stock market fell today."]}),
        )
        .await;

        assert_eq!(status, 200, "{body}");
        let vectors: Vec<Vec<f64>> = body["data"]
            .as_array()
            .expect("embeddings come back as data")
            .iter()
            .map(|item| {
                item["embedding"]
                    .as_array()
                    .expect("each item has an embedding")
                    .iter()
                    .map(|x| x.as_f64().unwrap())
                    .collect()
            })
            .collect();
        assert_eq!(vectors.len(), 2, "{body}");
        assert!(!vectors[0].is_empty());
        assert_eq!(vectors[0].len(), vectors[1].len());
        assert_ne!(vectors[0], vectors[1]);
    });
}

/// An image in a chat message reaches a vision model through its projector, as with llama-server
/// started with `--mmproj`: a plain red picture is called red.
#[test]
fn an_image_in_a_chat_message_is_read_by_a_vision_model() {
    on_the_vision_model(|host, vision| async move {
        let manager = host.manager();
        host.load_target(&manager, vision.target(&host, 4096))
            .await
            .expect("the vision model and its projector load");
        let image = format!(
            "data:image/bmp;base64,{}",
            base64(&solid_bmp(64, [255, 0, 0]))
        );

        let (status, body) = serve_json(
            &manager,
            "/v1/chat/completions",
            json!({
                "messages": [{"role": "user", "content": [
                    {"type": "image_url", "image_url": {"url": image}},
                    {"type": "text", "text": "What colour is this picture? Answer with one word."},
                ]}],
                "temperature": 0, "max_tokens": 8,
            }),
        )
        .await;

        assert_eq!(status, 200, "{body}");
        let reply = body["choices"][0]["message"]["content"]
            .as_str()
            .unwrap()
            .to_lowercase();
        assert!(reply.contains("red"), "{body}");
    });
}

/// A square 24-bit BMP of one colour (`[r, g, b]`), a format llama.cpp's image reader takes.
fn solid_bmp(side: u32, [r, g, b]: [u8; 3]) -> Vec<u8> {
    let row = (side * 3).div_ceil(4) * 4;
    let pixels = row * side;
    let mut bmp = Vec::with_capacity(54 + pixels as usize);
    bmp.extend_from_slice(b"BM");
    bmp.extend_from_slice(&(54 + pixels).to_le_bytes());
    bmp.extend_from_slice(&[0; 4]);
    bmp.extend_from_slice(&54u32.to_le_bytes());
    bmp.extend_from_slice(&40u32.to_le_bytes());
    bmp.extend_from_slice(&side.to_le_bytes());
    bmp.extend_from_slice(&side.to_le_bytes());
    bmp.extend_from_slice(&1u16.to_le_bytes());
    bmp.extend_from_slice(&24u16.to_le_bytes());
    bmp.extend_from_slice(&[0; 4]);
    bmp.extend_from_slice(&pixels.to_le_bytes());
    bmp.extend_from_slice(&2835u32.to_le_bytes());
    bmp.extend_from_slice(&2835u32.to_le_bytes());
    bmp.extend_from_slice(&[0; 8]);
    for _ in 0..side {
        for _ in 0..side {
            bmp.extend_from_slice(&[b, g, r]);
        }
        bmp.resize(bmp.len() + (row - side * 3) as usize, 0);
    }
    bmp
}

fn base64(bytes: &[u8]) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
    for chunk in bytes.chunks(3) {
        let n = chunk
            .iter()
            .enumerate()
            .fold(0u32, |n, (i, byte)| n | u32::from(*byte) << (16 - 8 * i));
        for i in 0..4 {
            if i <= chunk.len() {
                out.push(ALPHABET[(n >> (18 - 6 * i) & 63) as usize] as char);
            } else {
                out.push('=');
            }
        }
    }
    out
}

#[test]
fn min_p_and_the_repeat_penalty_reach_the_sampler() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let ask = |extra: Value| {
            let mut body = json!({"messages": [{"role": "user", "content": "Tell me a story."}],
                                  "max_tokens": 48, "seed": 7, "temperature": 1.5,
                                  "chat_template_kwargs": {"enable_thinking": false}});
            body.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            body
        };

        let (_, plain) =
            serve_json(&manager, "/v1/chat/completions", ask(json!({"min_p": 0.0}))).await;
        let (_, narrowed) = serve_json(
            &manager,
            "/v1/chat/completions",
            ask(json!({"min_p": 0.5, "repeat_penalty": 1.3})),
        )
        .await;

        assert_ne!(
            plain["choices"][0]["message"]["content"], narrowed["choices"][0]["message"]["content"],
            "the same seed gave the same text with and without min_p"
        );
        let (_, props) = serve_json(&manager, "/props", Value::Null).await;
        assert!(
            props["default_generation_settings"]["params"]["min_p"].is_number(),
            "{props}"
        );
    });
}

#[test]
fn tokenize_and_detokenize_round_trip() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let (status, tokens) =
            serve_json(&manager, "/tokenize", json!({"content": "Hello world"})).await;
        let (_, text) =
            serve_json(&manager, "/detokenize", json!({"tokens": tokens["tokens"]})).await;

        assert_eq!(status, 200);
        assert!(!tokens["tokens"].as_array().unwrap().is_empty());
        assert_eq!(text["content"].as_str().unwrap().trim(), "Hello world");
    });
}

#[test]
fn a_second_turn_reuses_the_first_turns_prompt_even_after_another_request_in_between() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let first_turn = vec![
            json!({"role": "system", "content": "You are a helpful assistant. ".repeat(40)}),
            json!({"role": "user", "content": "Name a fruit."}),
        ];

        let (_, first) = complete(&manager, &first_turn).await;
        let (_, _title) = complete(
            &manager,
            &[json!({"role": "user", "content": "Write a three word title for a chat about fruit."})],
        )
        .await;
        let mut second_turn = first_turn.clone();
        second_turn.push(
            json!({"role": "assistant", "content": first["choices"][0]["message"]["content"]}),
        );
        second_turn.push(json!({"role": "user", "content": "And a vegetable?"}));
        let (_, second) = complete(&manager, &second_turn).await;

        let reused = second["timings"]["cache_n"].as_u64().unwrap();
        let read = second["timings"]["prompt_n"].as_u64().unwrap();
        println!("second turn: {reused} tokens reused, {read} read");
        assert!(
            reused > 200,
            "the second turn reused {reused} tokens and read {read}"
        );
    });
}

#[test]
fn an_unknown_path_is_refused_with_a_message_naming_it() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let (status, body) = serve_json(&manager, "/tools", json!({})).await;

        assert_eq!(status, 404);
        assert!(
            body["error"]["message"]
                .as_str()
                .unwrap()
                .contains("/tools"),
            "{body}"
        );
    });
}

#[test]
fn cancelling_a_stream_part_way_stops_it_and_the_next_request_works() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let cancel = CancelFlag::new();
        let response = manager
            .serve(
                post(
                    "/v1/chat/completions",
                    json!({"messages": [{"role": "user", "content": "Count to one thousand."}],
                           "max_tokens": 2048, "stream": true}),
                ),
                cancel.clone(),
            )
            .await
            .unwrap();
        let ServedBody::Stream(mut chunks) = response.body else {
            panic!("not a stream")
        };
        let reading = tokio::task::spawn_blocking(move || {
            let mut read = 0;
            while let Ok(Some(_)) = chunks.next_chunk() {
                read += 1;
            }
            read
        });
        tokio::time::sleep(Duration::from_millis(500)).await;

        let cancelled_at = Instant::now();
        cancel.cancel();
        let read = reading.await.unwrap();
        let latency = cancelled_at.elapsed();
        let (status, _) = serve_json(&manager, "/tokenize", json!({"content": "Hi"})).await;

        assert!(read > 0);
        assert!(
            latency < STOP_LIMIT,
            "the stream ran {latency:?} after the cancel"
        );
        assert_eq!(status, 200);
        println!("stream cancel latency: {latency:?}");
    });
}

#[test]
fn cancelling_a_request_that_is_not_streamed_stops_it() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let cancel = CancelFlag::new();
        let waiting = tokio::spawn({
            let manager = manager.clone();
            let cancel = cancel.clone();
            async move {
                manager
                    .serve(
                        post(
                            "/v1/chat/completions",
                            json!({"messages": [{"role": "user", "content": "Count to one thousand."}],
                                   "max_tokens": 2048}),
                        ),
                        cancel,
                    )
                    .await
            }
        });
        tokio::time::sleep(Duration::from_millis(500)).await;

        let cancelled_at = Instant::now();
        cancel.cancel();
        let answered = waiting.await.unwrap();
        let latency = cancelled_at.elapsed();

        assert!(answered.is_ok(), "{:?}", answered.err());
        assert!(
            latency < STOP_LIMIT,
            "the request ran {latency:?} after the cancel"
        );
        println!("request cancel latency: {latency:?}");
    });
}

// --- Loading and unloading ---

#[test]
fn unloading_closes_the_server() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        assert_eq!(host.live_servers(), 1);

        manager.unload().await.expect("the model unloads");

        assert_eq!(host.live_servers(), 0);
    });
}

#[test]
fn unloading_during_a_prefill_stops_it_and_closes_the_server_without_a_crash() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let generation = manager
            .generate(chat(&long_prompt(), capped(16)))
            .await
            .expect("the gate is free");
        tokio::time::sleep(CANCEL_AFTER).await;

        let unload_time = time_to_unload(&manager).await;
        let reply = Reply::read(generation).await;

        assert_eq!(host.live_servers(), 0, "the server outlived the unload");
        assert!(reply.ending.is_err(), "the prefill ended normally");
        assert!(
            unload_time < UNLOAD_LIMIT,
            "the unload took {unload_time:?}"
        );
        println!("unload during a prefill: {unload_time:?}");
        manager
            .unload()
            .await
            .expect("a second unload of an empty engine is fine");
    });
}

#[test]
fn unloading_while_a_served_stream_is_read_ends_it_and_closes_the_server() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let response = serve(
            &manager,
            "POST",
            "/v1/chat/completions",
            json!({"messages": [{"role": "user", "content": "Count to one thousand."}],
                   "max_tokens": 2048, "stream": true}),
        )
        .await;
        let reading = tokio::spawn(every_chunk(response));
        tokio::time::sleep(Duration::from_millis(500)).await;

        let unload_time = time_to_unload(&manager).await;
        let read = tokio::time::timeout(STOP_LIMIT, reading)
            .await
            .expect("the stream ended")
            .unwrap();

        assert_eq!(host.live_servers(), 0, "the server outlived the unload");
        assert!(read.is_ok(), "{read:?}");
        assert!(
            unload_time < UNLOAD_LIMIT,
            "the unload took {unload_time:?}"
        );
    });
}

// --- The realtime WebSocket ---

fn realtime(path: &str) -> ServeRequest {
    ServeRequest {
        method: "GET".to_owned(),
        path: path.to_owned(),
        ..ServeRequest::default()
    }
}

/// The socket's next message, read off the runtime as the SDK reads it.
async fn next_message(socket: &Arc<dyn ServedSocket>) -> Option<SocketMessage> {
    let socket = Arc::clone(socket);
    tokio::time::timeout(
        STOP_LIMIT,
        tokio::task::spawn_blocking(move || socket.next()),
    )
    .await
    .expect("the socket answered in time")
    .unwrap()
}

#[test]
fn the_realtime_socket_answers_a_text_model_with_llama_servers_own_error_then_closes() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let socket: Arc<dyn ServedSocket> = Arc::from(
            manager
                .open_socket(realtime("/v1/realtime"))
                .expect("the socket opens"),
        );
        let first = next_message(&socket).await;
        let after = next_message(&socket).await;

        let Some(SocketMessage::Text(event)) = first else {
            panic!("expected a text event, got {first:?}");
        };
        let event: Value = serde_json::from_slice(&event).unwrap();
        assert_eq!(event["type"], "error", "{event}");
        assert!(
            event["error"]["message"]
                .as_str()
                .unwrap()
                .contains("does not support realtime"),
            "{event}"
        );
        assert_eq!(after, None, "the handler closed the socket");
        assert!(
            !socket.send(SocketMessage::Text(b"{}".to_vec())),
            "a closed session takes nothing"
        );
    });
}

#[test]
fn a_socket_path_the_server_does_not_serve_is_refused_naming_it() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");

        let refused = manager.open_socket(realtime("/v1/elsewhere")).err();

        let message = refused.expect("refused").to_string();
        assert!(message.contains("/v1/elsewhere"), "{message}");
        assert!(message.contains("/v1/realtime"), "{message}");
    });
}

#[test]
fn unloading_with_a_realtime_session_still_held_ends_it_and_closes_the_server() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        host.load(&manager, None).await.expect("the model loads");
        let socket: Arc<dyn ServedSocket> = Arc::from(
            manager
                .open_socket(realtime("/v1/realtime"))
                .expect("the socket opens"),
        );

        let unload_time = time_to_unload(&manager).await;

        assert_eq!(host.live_servers(), 0, "the server outlived the unload");
        assert!(
            unload_time < UNLOAD_LIMIT,
            "the unload took {unload_time:?}"
        );
        assert_eq!(
            next_message(&socket).await,
            None,
            "the session ended with the server"
        );
        assert!(!socket.send(SocketMessage::Text(b"{}".to_vec())));
        drop(socket);
    });
}

/// One spoken reply over the realtime socket, the way the daemon asks for one: the session is
/// updated, a text turn added, a reply requested, and audio and its transcript come back before
/// `response.done`.
#[test]
fn a_realtime_session_on_an_audio_model_speaks_its_reply() {
    on_the_audio_model(|host, audio| async move {
        let manager = host.manager();
        host.load_target(&manager, audio.target(&host, 4096))
            .await
            .expect("the audio model and its projector load");
        let socket: Arc<dyn ServedSocket> = Arc::from(
            manager
                .open_socket(realtime("/v1/realtime"))
                .expect("the socket opens"),
        );
        let send = |event: Value| {
            assert!(socket.send(SocketMessage::Text(event.to_string().into_bytes())));
        };

        let mut kinds = Vec::new();
        let mut audio_bytes = 0usize;
        let mut transcript = String::new();
        while let Some(message) = next_realtime_message(&socket).await {
            let SocketMessage::Text(event) = message else {
                panic!("realtime events are text");
            };
            let event: Value = serde_json::from_slice(&event).unwrap();
            let kind = event["type"].as_str().unwrap_or_default().to_owned();
            match kind.as_str() {
                "session.created" => send(json!({"type": "session.update", "session": {
                    "output_modalities": ["text", "audio"],
                    "instructions": "Answer briefly.", "max_output_tokens": 64}})),
                "session.updated" => {
                    send(
                        json!({"type": "conversation.item.create", "item": {"type": "message",
                        "role": "user", "content": [{"type": "input_text",
                        "text": "Say hello in one short sentence."}]}}),
                    );
                    send(json!({"type": "response.create"}));
                }
                "response.output_audio.delta" => {
                    audio_bytes += event["delta"].as_str().unwrap().len() * 3 / 4;
                }
                "response.output_text.delta" | "response.output_audio_transcript.delta" => {
                    transcript.push_str(event["delta"].as_str().unwrap());
                }
                "error" => panic!("the engine answered with an error: {event}"),
                _ => {}
            }
            kinds.push(kind.clone());
            if kind == "response.done" {
                break;
            }
        }
        socket.close_input();

        assert_eq!(
            kinds.last().map(String::as_str),
            Some("response.done"),
            "{kinds:?}"
        );
        assert!(audio_bytes > 1000, "only {audio_bytes} bytes of audio");
        assert!(!transcript.trim().is_empty(), "{kinds:?}");
        assert_eq!(
            next_realtime_message(&socket).await,
            None,
            "the session ends once its input closes"
        );
        println!("spoken reply: {audio_bytes} bytes of audio, transcript {transcript:?}");
    });
}

/// A realtime event, with the time a CPU reply of a few seconds needs.
async fn next_realtime_message(socket: &Arc<dyn ServedSocket>) -> Option<SocketMessage> {
    let socket = Arc::clone(socket);
    tokio::time::timeout(
        Duration::from_secs(240),
        tokio::task::spawn_blocking(move || socket.next()),
    )
    .await
    .expect("the socket answered in time")
    .unwrap()
}

#[test]
fn a_model_that_does_not_exist_opens_no_server_and_says_why() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        let missing = host.model.with_file_name("no-such-model.gguf");

        let failure = host
            .load_target(&manager, host.target_at(&missing, None))
            .await
            .err();

        let Some(EngineError::ModelLoadFailed(reason)) = failure else {
            panic!("expected ModelLoadFailed, got {failure:?}");
        };
        assert!(reason.contains("no-such-model.gguf"), "{reason}");
        assert_eq!(host.live_servers(), 0);
    });
}

#[test]
fn llama_server_options_reach_the_server_and_unsafe_ones_are_refused_by_name() {
    on_the_real_library(|host| async move {
        let manager = host.manager();
        let mut target = host.target(None);
        target.llama.args = ["-c", "1024", "--temp", "0.3", "-np", "2"]
            .map(str::to_owned)
            .to_vec();

        let loaded = host
            .load_target(&manager, target)
            .await
            .expect("the model loads");
        let (_, props) = serve_json(&manager, "/props", Value::Null).await;
        manager.unload().await.unwrap();
        let mut refused = host.target(None);
        refused.llama.args = vec!["--rpc".to_owned(), "127.0.0.1:50052".to_owned()];
        let failure = host.load_target(&manager, refused).await.err();

        assert_eq!(
            loaded.info.context_size, 512,
            "two slots without a unified cache share 1024 tokens"
        );
        assert_eq!(props["total_slots"], 2);
        let temperature = props["default_generation_settings"]["params"]["temperature"]
            .as_f64()
            .unwrap();
        assert!((temperature - 0.3).abs() < 1e-6, "{temperature}");
        let Some(EngineError::ModelLoadFailed(reason)) = failure else {
            panic!("expected ModelLoadFailed, got {failure:?}");
        };
        assert!(reason.contains("--rpc"), "{reason}");
        assert_eq!(host.live_servers(), 0);
    });
}

#[test]
fn twenty_load_chat_unload_cycles_leave_no_server_behind() {
    on_the_real_library(|host| async move {
        let manager = host.manager();

        for cycle in 1..=LOAD_UNLOAD_CYCLES {
            host.load(&manager, Some(SMALL_CONTEXT))
                .await
                .unwrap_or_else(|e| panic!("cycle {cycle}: {e}"));
            Reply::to(&manager, chat("Hi.", capped(4)))
                .await
                .assert_streamed_in_order();
            manager.unload().await.expect("the model unloads");

            assert_eq!(host.live_servers(), 0, "cycle {cycle} left a server");
        }
    });
}

#[test]
fn a_load_whose_progress_goes_quiet_is_stopped_by_the_stall_watch() {
    on_the_real_library(|host| async move {
        let manager = host.manager_over(host.backend_whose_progress_goes_quiet(), SHORT_STALL);

        let failure = host.load(&manager, None).await.err();

        assert_eq!(
            failure,
            Some(EngineError::ModelLoadFailed(STALLED_LOAD.to_owned()))
        );
        // llama.cpp cannot stop a load part way: the abandoned load closes its server once done.
        host.eventually_no_server().await;
        manager
            .claim_load(host.target(None))
            .expect("the stalled load released the lifecycle")
            .abandon();
    });
}

// --- A DFlash-family draft (LFM3-1.7B and its DSpark draft) ---

#[test]
fn a_dspark_draft_proposes_tokens_the_model_keeps_and_says_so_in_the_timings() {
    on_the_draft_pair(|host, pair| async move {
        let manager = host.manager();
        let mut target = host.target_at(&pair.target, None);
        target.llama.draft_model = Some(pair.draft.clone());

        host.load_target(&manager, target)
            .await
            .expect("the model and its draft load");
        let (status, body) = serve_json(
            &manager,
            "/v1/chat/completions",
            json!({"messages": [{"role": "user", "content": "What is the capital of France?"}],
                   "max_tokens": 48, "temperature": 0}),
        )
        .await;
        let typed = Reply::to(&manager, chat("What is the capital of France?", greedy())).await;

        assert_eq!(status, 200, "{body}");
        let proposed = body["timings"]["draft_n"].as_u64().unwrap_or(0);
        let accepted = body["timings"]["draft_n_accepted"].as_u64().unwrap_or(0);
        assert!(proposed > 0 && accepted > 0, "{}", body["timings"]);
        typed.assert_streamed_in_order();
        assert!(
            typed.events.iter().any(
                |event| matches!(event, EngineEvent::Drafted { proposed, .. } if *proposed > 0)
            ),
            "{:?}",
            typed.events
        );
        println!("draft: {accepted} of {proposed} kept; {}", body["timings"]);
    });
}

#[test]
fn a_regenerated_reply_on_a_hybrid_model_reuses_its_prompt() {
    on_the_draft_pair(|host, pair| async move {
        let manager = host.manager();
        host.load_target(&manager, host.target_at(&pair.target, None))
            .await
            .expect("the model loads");
        let messages = [
            json!({"role": "system", "content": "You are a helpful assistant. ".repeat(40)}),
            json!({"role": "user", "content": "Name a fruit."}),
        ];

        complete(&manager, &messages).await;
        let (_, again) = complete(&manager, &messages).await;

        let reused = again["timings"]["cache_n"].as_u64().unwrap();
        println!(
            "regenerate: {reused} tokens reused, {} read",
            again["timings"]["prompt_n"]
        );
        assert!(reused > 200, "{}", again["timings"]);
    });
}

// --- The harness ---

/// Runs `test` on a single-threaded runtime with the host library, once it is this test's turn.
/// The live-server count is process-wide, so a turn starts with no server open and ends only once
/// every manager the test drove is shut down.
fn on_the_real_library<F, Fut>(test: F)
where
    F: FnOnce(Arc<Host>) -> Fut,
    Fut: Future<Output = ()>,
{
    let Some(host) = Host::from_env().map(Arc::new) else {
        return;
    };
    run_on(host, test);
}

fn on_the_draft_pair<F, Fut>(test: F)
where
    F: FnOnce(Arc<Host>, Arc<DraftPair>) -> Fut,
    Fut: Future<Output = ()>,
{
    let (Some(target), Some(draft)) = (
        env_path("TURBOLLM_TEST_DRAFT_TARGET_GGUF"),
        env_path("TURBOLLM_TEST_DRAFT_GGUF"),
    ) else {
        println!(
            "skipped: TURBOLLM_TEST_DRAFT_TARGET_GGUF and TURBOLLM_TEST_DRAFT_GGUF are not both set"
        );
        return;
    };
    let Some(host) = Host::from_env().map(Arc::new) else {
        return;
    };
    let pair = Arc::new(DraftPair { target, draft });
    run_on(host, |host| test(host, pair));
}

fn on_the_audio_model<F, Fut>(test: F)
where
    F: FnOnce(Arc<Host>, Arc<ProjectedModel>) -> Fut,
    Fut: Future<Output = ()>,
{
    on_a_projected_model(
        "TURBOLLM_TEST_AUDIO_GGUF",
        "TURBOLLM_TEST_AUDIO_MMPROJ",
        test,
    );
}

fn on_the_vision_model<F, Fut>(test: F)
where
    F: FnOnce(Arc<Host>, Arc<ProjectedModel>) -> Fut,
    Fut: Future<Output = ()>,
{
    on_a_projected_model(
        "TURBOLLM_TEST_VISION_GGUF",
        "TURBOLLM_TEST_VISION_MMPROJ",
        test,
    );
}

/// A model and its projector, named by two variables: the test skips without both, on CI too.
fn on_a_projected_model<F, Fut>(model_var: &str, mmproj_var: &str, test: F)
where
    F: FnOnce(Arc<Host>, Arc<ProjectedModel>) -> Fut,
    Fut: Future<Output = ()>,
{
    let (Some(model), Some(mmproj)) = (env_path(model_var), env_path(mmproj_var)) else {
        println!("skipped: {model_var} and {mmproj_var} are not both set");
        return;
    };
    let Some(host) = Host::from_env().map(Arc::new) else {
        return;
    };
    let projected = Arc::new(ProjectedModel { model, mmproj });
    run_on(host, |host| test(host, projected));
}

/// A model that reads images or audio through its multimodal projector (`--mmproj`).
struct ProjectedModel {
    model: PathBuf,
    mmproj: PathBuf,
}

impl ProjectedModel {
    fn target(&self, host: &Host, context_size: u32) -> LoadTarget {
        let mut target = host.target_at(&self.model, Some(context_size));
        target.llama.args = vec![
            "--mmproj".to_owned(),
            self.mmproj.to_string_lossy().into_owned(),
        ];
        target
    }
}

struct DraftPair {
    target: PathBuf,
    draft: PathBuf,
}

fn run_on<F, Fut>(host: Arc<Host>, test: F)
where
    F: FnOnce(Arc<Host>) -> Fut,
    Fut: Future<Output = ()>,
{
    let _turn = take_turn();
    assert_eq!(host.live_servers(), 0, "an earlier test left a server open");
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .expect("a test runtime");

    let outcome = panic::catch_unwind(AssertUnwindSafe(|| {
        runtime.block_on(test(Arc::clone(&host)));
    }));
    runtime.block_on(host.shut_down_managers());
    runtime.block_on(host.eventually_no_server());

    if let Err(failure) = outcome {
        panic::resume_unwind(failure);
    }
}

/// The host build and the model the environment names, a handle on the library's test probe, and
/// every manager the test drives.
struct Host {
    library_dir: PathBuf,
    model: PathBuf,
    probe: Library,
    managers: Mutex<Vec<EngineManager>>,
}

impl Host {
    fn from_env() -> Option<Host> {
        let NativeTestEnv { library_dir, model } = NativeTestEnv::read()?;
        let probe = open_base_library(&library_dir);
        Some(Host {
            library_dir,
            model,
            probe,
            managers: Mutex::new(Vec::new()),
        })
    }

    fn manager(&self) -> EngineManager {
        self.manager_over(
            LlamaBackend::new(Some(self.library_dir.clone())),
            LOAD_STALL,
        )
    }

    /// A manager the harness shuts down when the test ends, still inside the test's turn.
    fn manager_over(&self, backend: LlamaBackend, stall: Duration) -> EngineManager {
        let manager = manager_over(backend, stall, std::env::temp_dir());
        self.driven_managers().push(manager.clone());
        manager
    }

    /// Bounded, so a shutdown that never frees its model fails the test instead of hanging CI.
    async fn shut_down_managers(&self) {
        let managers = std::mem::take(&mut *self.driven_managers());
        for manager in managers {
            tokio::time::timeout(SHUTDOWN_LIMIT, manager.shutdown())
                .await
                .unwrap_or_else(|_| panic!("a manager did not shut down in {SHUTDOWN_LIMIT:?}"));
        }
    }

    async fn eventually_no_server(&self) {
        let deadline = Instant::now() + SHUTDOWN_LIMIT;
        while self.live_servers() != 0 {
            assert!(
                Instant::now() < deadline,
                "a server is still open after {SHUTDOWN_LIMIT:?}"
            );
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    }

    fn driven_managers(&self) -> MutexGuard<'_, Vec<EngineManager>> {
        self.managers.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// The real library, with every load progress report after the first held back.
    fn backend_whose_progress_goes_quiet(&self) -> LlamaBackend {
        let library_dir = self.library_dir.clone();
        LlamaBackend::over(move || {
            let chosen = variant::load_best(Some(&library_dir))?;
            let calls = QuietAfterFirstProgress {
                library: LlamaApi::resolve(chosen.library)?,
            };
            Ok(LoadedLibrary {
                calls: Arc::new(calls),
                file: chosen.file,
            })
        })
    }

    async fn load(
        &self,
        manager: &EngineManager,
        context_size: Option<u32>,
    ) -> Result<LoadedModelInfo, EngineError> {
        self.load_target(manager, self.target(context_size)).await
    }

    async fn load_target(
        &self,
        manager: &EngineManager,
        target: LoadTarget,
    ) -> Result<LoadedModelInfo, EngineError> {
        manager
            .claim_load(target)
            .expect("nothing else is loading")
            .run()
            .await
    }

    async fn greedy_reply_on_a_fresh_load(&self, manager: &EngineManager) -> Reply {
        self.load(manager, None).await.expect("the model loads");
        let reply = Reply::to(manager, chat(GREEDY_PROMPT, greedy())).await;
        manager.unload().await.expect("the model unloads");
        reply
    }

    fn target(&self, context_size: Option<u32>) -> LoadTarget {
        self.target_at(&self.model, context_size)
    }

    fn target_at(&self, model: &Path, context_size: Option<u32>) -> LoadTarget {
        LoadTarget {
            model_ref: ModelRef::File(model.to_string_lossy().into_owned()),
            id: "test-gguf".to_owned(),
            format: ModelFormat::Gguf,
            engine: EngineId::new(EngineId::LLAMA_CPP_CPU),
            path: model.to_path_buf(),
            context_size,
            threads: None,
            backend: Backend::Auto,
            llama: LlamaSettings::default(),
        }
    }

    /// `tl_llama_live_servers`, the test probe the host build exports.
    fn live_servers(&self) -> i32 {
        type LiveServersFn = unsafe extern "C" fn() -> i32;
        // SAFETY: the signature is the header's `int32_t tl_llama_live_servers(void)`.
        unsafe {
            let live_servers = self
                .probe
                .get::<LiveServersFn>(b"tl_llama_live_servers")
                .expect("the host build exports its test probe");
            live_servers()
        }
    }
}

/// The same file the backend opens; the loader hands both the one instance of the library.
fn open_base_library(library_dir: &Path) -> Library {
    let path = library_dir.join(library_file_name(Variant::Base.library_stem()));
    // SAFETY: the library is ours; its initialisers only set up llama.cpp's static state.
    unsafe { Library::new(&path) }.unwrap_or_else(|e| panic!("{}: {e}", path.display()))
}

fn env_path(name: &str) -> Option<PathBuf> {
    std::env::var_os(name)
        .filter(|value| !value.is_empty())
        .map(PathBuf::from)
}

async fn time_to_unload(manager: &EngineManager) -> Duration {
    let started = Instant::now();
    manager.unload().await.expect("the model unloads");
    started.elapsed()
}

fn post(path: &str, body: Value) -> ServeRequest {
    ServeRequest {
        method: "POST".to_owned(),
        path: path.to_owned(),
        headers: vec![("Content-Type".to_owned(), "application/json".to_owned())],
        body: body.to_string().into_bytes(),
        ..ServeRequest::default()
    }
}

async fn serve(manager: &EngineManager, method: &str, path: &str, body: Value) -> ServedResponse {
    let mut request = post(path, body);
    request.method = method.to_owned();
    if method == "GET" {
        request.body.clear();
    }
    manager
        .serve(request, CancelFlag::new())
        .await
        .expect("the request is served")
}

/// A request's status and JSON body: a `Null` body is a GET.
async fn serve_json(manager: &EngineManager, path: &str, body: Value) -> (u16, Value) {
    let method = if body.is_null() { "GET" } else { "POST" };
    let response = serve(manager, method, path, body).await;
    let status = response.status;
    let bytes = read_body(response.body).await.unwrap();
    let value = serde_json::from_slice(&bytes)
        .unwrap_or_else(|e| panic!("{e}: {}", String::from_utf8_lossy(&bytes)));
    (status, value)
}

/// A greedy chat completion without thinking.
async fn complete(manager: &EngineManager, messages: &[Value]) -> (u16, Value) {
    serve_json(
        manager,
        "/v1/chat/completions",
        json!({"messages": messages, "max_tokens": 24, "temperature": 0,
               "chat_template_kwargs": {"enable_thinking": false}}),
    )
    .await
}

async fn every_chunk(response: ServedResponse) -> Result<Vec<u8>, EngineError> {
    assert!(
        matches!(response.body, ServedBody::Stream(_)),
        "a full body where a stream was expected"
    );
    read_body(response.body).await
}

async fn read_body(body: ServedBody) -> Result<Vec<u8>, EngineError> {
    let mut chunks = match body {
        ServedBody::Full(bytes) => return Ok(bytes),
        ServedBody::Stream(chunks) => chunks,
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

/// Everything one generation streamed, and how it ended.
struct Reply {
    events: Vec<EngineEvent>,
    ending: Result<(), EngineError>,
}

impl Reply {
    async fn to(manager: &EngineManager, request: GenerateRequest) -> Reply {
        match manager.generate(request).await {
            Ok(generation) => Reply::read(generation).await,
            Err(refused) => Reply {
                events: Vec::new(),
                ending: Err(refused),
            },
        }
    }

    async fn read(mut generation: Generation) -> Reply {
        let mut events = Vec::new();
        loop {
            match generation.next().await {
                Ok(Some(event)) => events.push(event),
                Ok(None) => {
                    return Reply {
                        events,
                        ending: Ok(()),
                    };
                }
                Err(failure) => {
                    return Reply {
                        events,
                        ending: Err(failure),
                    };
                }
            }
        }
    }

    /// The prefill's progress up to the whole prompt, `Prefilled`, then text and reasoning, then
    /// `Drafted` when a draft ran and `Done` with a reason and the token counts.
    fn assert_streamed_in_order(&self) {
        assert!(self.ending.is_ok(), "the reply failed: {:?}", self.ending);
        let reported = self
            .events
            .iter()
            .take_while(|event| matches!(event, EngineEvent::PrefillProgress { .. }))
            .count();
        let (progress, rest) = self.events.split_at(reported);
        let [first, middle @ .., last] = rest else {
            panic!("too few events: {:?}", self.events);
        };
        let EngineEvent::Prefilled { prompt_tokens, .. } = first else {
            panic!("first event after the progress {first:?}");
        };
        assert!(*prompt_tokens > 0);
        assert!(
            matches!(progress.last(), Some(EngineEvent::PrefillProgress { processed, total, .. })
                if processed == total && total == prompt_tokens),
            "the progress {progress:?} of a {prompt_tokens}-token prompt"
        );
        let middle = match middle.last() {
            Some(EngineEvent::Drafted { .. }) => &middle[..middle.len() - 1],
            _ => middle,
        };
        assert!(
            middle.iter().all(is_piece),
            "between Prefilled and Done: {middle:?}"
        );
        assert!(
            matches!(
                last,
                EngineEvent::Done { reason: FinishReason::Stop | FinishReason::Length, completion_tokens, .. }
                    if *completion_tokens > 0
            ),
            "last event {last:?}"
        );
    }

    fn pieces(&self) -> Vec<&EngineEvent> {
        self.events.iter().filter(|event| is_piece(event)).collect()
    }

    fn text(&self) -> String {
        self.events
            .iter()
            .filter_map(|event| match event {
                EngineEvent::Text(text) => Some(text.as_str()),
                _ => None,
            })
            .collect()
    }

    fn has_prefilled(&self) -> bool {
        self.events
            .iter()
            .any(|event| matches!(event, EngineEvent::Prefilled { .. }))
    }
}

fn is_piece(event: &EngineEvent) -> bool {
    matches!(event, EngineEvent::Text(_) | EngineEvent::Reasoning(_))
}

fn chat(text: &str, params: GenerationParams) -> GenerateRequest {
    GenerateRequest {
        messages: vec![ChatMessage {
            role: Role::User,
            content: MessageContent::Text(text.to_owned()),
        }],
        params,
    }
}

fn capped(max_tokens: u32) -> GenerationParams {
    GenerationParams {
        max_tokens: Some(max_tokens),
        ..GenerationParams::default()
    }
}

/// The determinism rule of arch 9: temperature 0, a fixed seed, the same model file.
fn greedy() -> GenerationParams {
    GenerationParams {
        temperature: Some(0.0),
        seed: Some(GREEDY_SEED),
        ..capped(GREEDY_MAX_TOKENS)
    }
}

fn long_prompt() -> String {
    "The quick brown fox jumps over the lazy dog. ".repeat(LONG_PROMPT_SENTENCES)
}

/// The real table, except that a load reports its first progress and then goes quiet for
/// `PROGRESS_SILENCE` before its second: a load the stall watch must stop (QA E-4).
struct QuietAfterFirstProgress {
    library: LlamaApi,
}

struct HeldBackProgress {
    forward: ProgressFn,
    forward_data: *mut c_void,
    reports: AtomicU32,
}

unsafe extern "C" fn hold_back_progress(progress: f32, data: *mut c_void) {
    // SAFETY: `data` is the `HeldBackProgress` that `server_open` keeps alive until the open returns.
    let held = unsafe { &*data.cast::<HeldBackProgress>() };
    if held.reports.fetch_add(1, Ordering::SeqCst) == 1 {
        std::thread::sleep(PROGRESS_SILENCE);
    }
    // SAFETY: the engine's own callback with the data it passed for this load.
    unsafe { (held.forward)(progress, held.forward_data) }
}

impl LlamaCalls for QuietAfterFirstProgress {
    fn backend_init(&self) {
        self.library.backend_init();
    }

    unsafe fn server_open(&self, request: &OpenRequest<'_>) -> Result<Server, String> {
        let held = HeldBackProgress {
            forward: request.progress.expect("the engine reports load progress"),
            forward_data: request.progress_data,
            reports: AtomicU32::new(0),
        };
        let quiet = OpenRequest {
            progress: Some(hold_back_progress),
            progress_data: std::ptr::from_ref(&held).cast_mut().cast::<c_void>(),
            ..*request
        };
        // SAFETY: `held` outlives the open; everything else is the caller's request.
        unsafe { self.library.server_open(&quiet) }
    }

    fn server_notes(&self, server: &Server) -> String {
        self.library.server_notes(server)
    }

    fn server_mode(&self, server: &Server) -> i32 {
        self.library.server_mode(server)
    }

    unsafe fn server_request(&self, server: &Server, request: &RawRequest<'_>) -> Option<Response> {
        // SAFETY: the caller's request, passed on unchanged.
        unsafe { self.library.server_request(server, request) }
    }

    fn response_head(&self, response: &Response) -> Head {
        self.library.response_head(response)
    }

    fn response_body(&self, response: &Response) -> Vec<u8> {
        self.library.response_body(response)
    }

    fn response_next(&self, response: &mut Response) -> Chunk {
        self.library.response_next(response)
    }

    fn response_free(&self, response: Response) {
        self.library.response_free(response);
    }

    fn server_close(&self, server: Server) {
        self.library.server_close(server);
    }
}
