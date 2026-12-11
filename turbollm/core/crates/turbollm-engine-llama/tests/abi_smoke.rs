//! The engine library's C ABI 5 (llama-server's engine in-process), reached through dlopen as the
//! engine reaches it. Needs a host build (`cargo xtask build-llama --host`): `TURBOLLM_LLAMA_LIB_DIR`
//! names its folder and `TURBOLLM_TEST_GGUF` a small model. Without them the tests skip, except on
//! CI, where they fail.

#[path = "support/native_host.rs"]
mod native_host;

use std::ffi::{CStr, CString, c_char};

use libloading::Library;
use turbollm_engine_llama::api::{
    ABI_VERSION, LlamaApi, LlamaCalls, OpenRequest, Placement, RawRequest, Server,
    TL_KV_ALLOC_GROW, TL_MODE_CPU,
};
use turbollm_engine_llama::variant::Variant;
use turbollm_platform::library_file_name;

use native_host::{NativeTestEnv, take_turn};

type AbiVersionFn = unsafe extern "C" fn() -> u32;
type LiveServersFn = unsafe extern "C" fn() -> i32;
type ModelShapeFn = unsafe extern "C" fn(*const c_char, *mut ModelShape);

/// Below this, Auto keeps a model on a Mali GPU in the hybrid (`placement.cpp`).
const AUTO_ALL_LAYERS_FROM: u64 = 900_000_000;

#[test]
fn the_library_speaks_the_cores_abi_version() {
    let Some(llama) = Llama::from_env() else {
        return;
    };

    // SAFETY: the signature is the header's `uint32_t tl_llama_abi_version(void)`.
    assert_eq!(
        unsafe { llama.function::<AbiVersionFn>("tl_llama_abi_version")() },
        ABI_VERSION
    );
}

#[test]
fn the_library_gives_llama_servers_own_version_and_help_text() {
    let Some(llama) = Llama::from_env() else {
        return;
    };

    let usage = llama.api.server_usage();

    // What llama-server prints for --version, then --help, in its sections: a reader of llama-server's
    // help (the daemon's probe) reads the in-app engine's options from it.
    let first_line = usage.lines().next().unwrap_or_default();
    assert!(first_line.starts_with("version: "), "{first_line}");
    assert!(!first_line.contains("commit unknown"), "{first_line}");
    let sections: Vec<&str> = usage
        .lines()
        .filter(|line| line.starts_with("----- "))
        .collect();
    assert_eq!(
        sections,
        [
            "----- common params -----",
            "----- sampling params -----",
            "----- speculative params -----",
            "----- example-specific params -----",
        ]
    );
    for option in [
        "--ctx-size",
        "--min-p",
        "--spec-type",
        "--jinja",
        "--mmproj",
        "--cache-ram",
    ] {
        assert!(usage.contains(option), "{option} is missing from:\n{usage}");
    }
}

#[test]
fn an_open_server_answers_and_counts_as_live_until_it_is_closed() {
    let Some(llama) = Llama::from_env() else {
        return;
    };
    let _turn = take_turn();

    let server = llama
        .open(&["-c", "512", "-t", "2"])
        .unwrap_or_else(|e| panic!("{e}"));
    assert_eq!(llama.live_servers(), 1);
    let (status, body) = llama.get(&server, "/health");
    assert_eq!(llama.api.server_mode(&server), TL_MODE_CPU);
    llama.api.server_close(server);

    assert_eq!(status, 200, "{body}");
    assert_eq!(llama.live_servers(), 0);
}

#[test]
fn options_that_exit_download_reach_the_network_write_files_or_choose_devices_are_refused_by_name()
{
    let Some(llama) = Llama::from_env() else {
        return;
    };
    let _turn = take_turn();

    for refused in [
        &["--version"][..],
        &["--list-devices"],
        &["-h"],
        &["-m", "/other.gguf"],
        &["-hf", "user/repo"],
        &["--rpc", "127.0.0.1:50052"],
        &["--log-file", "/tmp/x.log"],
        &["-ngl", "99"],
        &["-dev", "none"],
        &["--slot-save-path", "/tmp"],
        &["--api-key", "secret"],
    ] {
        let error = llama.open(refused).expect_err("the option was accepted");
        assert!(error.contains(refused[0]), "{refused:?}: {error}");
    }
    assert_eq!(llama.live_servers(), 0);
}

#[test]
fn an_option_llama_cpp_does_not_know_is_refused_with_llama_cpps_reason() {
    let Some(llama) = Llama::from_env() else {
        return;
    };
    let _turn = take_turn();

    let error = llama
        .open(&["--no-such-flag"])
        .expect_err("an unknown option was accepted");

    assert!(error.contains("--no-such-flag"), "{error}");
    assert_eq!(llama.live_servers(), 0);
}

#[test]
fn growing_the_kv_cache_does_not_leak_into_the_process_environment() {
    let Some(llama) = Llama::from_env() else {
        return;
    };
    let _turn = take_turn();
    // SAFETY: the tests that touch the environment take turns.
    unsafe { std::env::remove_var("LLAMA_KV_GROW") };

    let placement = Placement {
        mode: TL_MODE_CPU,
        kv_alloc: TL_KV_ALLOC_GROW,
        ..Placement::default()
    };
    let server = llama
        .open_placed(&["-c", "512"], placement)
        .unwrap_or_else(|e| panic!("{e}"));
    let after_open = std::env::var_os("LLAMA_KV_GROW");
    llama.api.server_close(server);

    assert_eq!(after_open, None);
}

#[test]
fn auto_reads_the_test_model_as_a_small_dense_model_from_its_header() {
    let Some(llama) = Llama::from_env() else {
        return;
    };

    let shape = llama.model_shape(&llama.model);

    assert!(shape.known, "{shape:?}");
    assert!(!shape.moe, "{shape:?}");
    assert!(
        (1..AUTO_ALL_LAYERS_FROM).contains(&shape.parameters),
        "{shape:?}"
    );
}

#[test]
fn a_file_that_is_not_a_gguf_has_no_shape() {
    let Some(llama) = Llama::from_env() else {
        return;
    };
    let folder = tempfile::tempdir().expect("a temporary folder");
    let not_a_model = folder.path().join("notes.gguf");
    std::fs::write(&not_a_model, "not a model").expect("the file is written");
    let path = CString::new(not_a_model.to_string_lossy().into_owned()).expect("no NUL");

    assert!(!llama.model_shape(&path).known);
}

/// `tl_model_shape`.
#[repr(C)]
#[derive(Debug, Default)]
struct ModelShape {
    known: bool,
    parameters: u64,
    moe: bool,
}

/// The table as the engine resolves it, and a second handle for the probes the engine never calls.
struct Llama {
    api: LlamaApi,
    probes: Library,
    model: CString,
}

impl Llama {
    fn from_env() -> Option<Llama> {
        let NativeTestEnv { library_dir, model } = NativeTestEnv::read()?;
        let library_path = library_dir.join(library_file_name(Variant::Base.library_stem()));
        // SAFETY: the library is ours; its initialisers only set up llama.cpp's static state.
        let load = || {
            unsafe { Library::new(&library_path) }
                .unwrap_or_else(|e| panic!("{}: {e}", library_path.display()))
        };
        let api = LlamaApi::resolve(load()).unwrap_or_else(|e| panic!("{e}"));
        api.backend_init();
        let model =
            CString::new(model.to_string_lossy().into_owned()).expect("model path holds a NUL");
        Some(Llama {
            api,
            probes: load(),
            model,
        })
    }

    fn open(&self, args: &[&str]) -> Result<Server, String> {
        self.open_placed(
            args,
            Placement {
                mode: TL_MODE_CPU,
                ..Placement::default()
            },
        )
    }

    fn open_placed(&self, args: &[&str], placement: Placement) -> Result<Server, String> {
        let args: Vec<CString> = args.iter().map(|arg| CString::new(*arg).unwrap()).collect();
        let request = OpenRequest {
            model_path: &self.model,
            args: &args,
            placement,
            log_path: None,
            progress: None,
            progress_data: std::ptr::null_mut(),
        };
        // SAFETY: no progress callback.
        unsafe { self.api.server_open(&request) }
    }

    fn get(&self, server: &Server, path: &str) -> (u16, String) {
        let path = CString::new(path).unwrap();
        let request = RawRequest {
            method: c"GET",
            path: &path,
            query: None,
            headers: None,
            body: &[],
            files: &[],
            should_stop: None,
            stop_data: std::ptr::null_mut(),
        };
        // SAFETY: no stop callback.
        let response = unsafe { self.api.server_request(server, &request) }.expect("a response");
        let head = self.api.response_head(&response);
        let body = String::from_utf8_lossy(&self.api.response_body(&response)).into_owned();
        self.api.response_free(response);
        (head.status, body)
    }

    fn model_shape(&self, path: &CStr) -> ModelShape {
        let mut shape = ModelShape::default();
        // SAFETY: the header's `void tl_llama_model_shape(const char *, tl_model_shape *)`.
        unsafe { self.function::<ModelShapeFn>("tl_llama_model_shape")(path.as_ptr(), &mut shape) };
        shape
    }

    fn live_servers(&self) -> i32 {
        // SAFETY: the header's `int32_t tl_llama_live_servers(void)`.
        unsafe { self.function::<LiveServersFn>("tl_llama_live_servers")() }
    }

    /// # Safety
    /// `F` must be the C signature the header declares for `name`.
    unsafe fn function<F: Copy>(&self, name: &str) -> F {
        // SAFETY: the caller vouches for the signature.
        let symbol = unsafe { self.probes.get::<F>(name.as_bytes()) };
        *symbol.unwrap_or_else(|e| panic!("{name}: {e}"))
    }
}
