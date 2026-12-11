//! The in-app engine serves llama-server's own API through a copy of llama-server's route table
//! (`native/src/server_engine.cpp`, `llama_server_routes`, and its one WebSocket). This checks the
//! copy against the llama.cpp the build pins: every route llama-server registers is served in-app
//! or is one the app leaves out on purpose, and every in-app route is still llama-server's. A
//! llama.cpp update that adds, renames or drops an endpoint fails here until the table follows it,
//! so the app never answers a new llama-server endpoint with a 404.
//!
//! Needs the llama.cpp source a host build fetches (`cargo xtask build-llama --host`), found beside
//! the folder `TURBOLLM_LLAMA_LIB_DIR` names. Without it the test skips, except on CI, where it fails.

use std::collections::BTreeSet;
use std::path::{Path, PathBuf};

/// llama-server's routes the app does not serve, each for its reason (server_engine.cpp says so
/// too): the CORS and MCP proxies and the built-in tools reach the network and run commands, and
/// the router's model events belong to a router the app does not run.
const LEFT_OUT: &[(&str, &str)] = &[
    ("GET", "/cors-proxy"),
    ("POST", "/cors-proxy"),
    ("GET", "/tools"),
    ("POST", "/tools"),
    ("GET", "/tools/tasks/events"),
    ("GET", "/tools/tasks/output"),
    ("POST", "/tools/tasks"),
    ("DELETE", "/tools/tasks"),
    ("GET", "/models/sse"),
];

type Routes = BTreeSet<(String, String)>;

#[test]
fn the_in_app_route_table_follows_llama_servers() {
    let Some(server_cpp) = llama_server_source() else {
        return;
    };
    let llama_server = registered_by_llama_server(&read(&server_cpp));
    let in_app = served_in_app(&read(&engine_source()));
    let left_out: Routes = LEFT_OUT
        .iter()
        .map(|(method, path)| ((*method).to_owned(), (*path).to_owned()))
        .collect();

    let missing: Vec<_> = llama_server
        .difference(&in_app)
        .filter(|route| !left_out.contains(*route))
        .collect();
    let stale: Vec<_> = in_app.difference(&llama_server).collect();
    let no_longer_registered: Vec<_> = left_out.difference(&llama_server).collect();

    assert!(
        missing.is_empty(),
        "llama-server registers routes the in-app engine does not serve; add them to \
         llama_server_routes in server_engine.cpp, or to LEFT_OUT here with a reason: {missing:?}"
    );
    assert!(
        stale.is_empty(),
        "the in-app engine serves routes llama-server no longer registers: {stale:?}"
    );
    assert!(
        no_longer_registered.is_empty(),
        "LEFT_OUT names routes llama-server no longer registers: {no_longer_registered:?}"
    );
    assert!(
        in_app.contains(&("POST".to_owned(), "/v1/chat/completions".to_owned())),
        "the in-app table was not read: {in_app:?}"
    );
}

#[test]
fn routes_are_read_from_registrations_and_table_entries() {
    let server_cpp = r#"
        ctx_http.get ("/health",       ex_wrapper(routes.get_health)); // public
        ctx_http.post("/v1/embeddings", ex_wrapper(routes.post_embeddings_oai));
        ctx_http.ws  ("/v1/realtime",   routes.ws_realtime);
        ctx_http.del ("/v1/stream",     ex_wrapper(stream_delete));
        if (!ctx_http.init(params)) {
    "#;
    // As in server_engine.cpp: the function's closing brace starts its line.
    let engine_cpp = r#"
// a comment naming get("/not-a-route")
std::vector<route> llama_server_routes(server_routes & routes) {
    const auto get  = [](const char * path, const handler & handle) { return route{}; };
    return {
        get("/health", routes.get_health),
        post("/v1/embeddings", routes.post_embeddings_oai),
        del("/v1/stream", server_stream_make_delete_handler()),
    };
}
    get("/after-the-table", routes.get_health),
    if (segments_of(path) != segments_of("/v1/realtime") || !state_->routes->ws_realtime) {
"#;
    let expected: Routes = [
        ("GET", "/health"),
        ("POST", "/v1/embeddings"),
        ("WS", "/v1/realtime"),
        ("DELETE", "/v1/stream"),
    ]
    .iter()
    .map(|(method, path)| ((*method).to_owned(), (*path).to_owned()))
    .collect();

    assert_eq!(registered_by_llama_server(server_cpp), expected);
    assert_eq!(served_in_app(engine_cpp), expected);
}

/// `ctx_http.<method> ("<path>", ...)` registrations in llama-server's `server.cpp`.
fn registered_by_llama_server(source: &str) -> Routes {
    let mut routes = Routes::new();
    for (start, _) in source.match_indices("ctx_http.") {
        let rest = &source[start + "ctx_http.".len()..];
        let name: String = rest
            .chars()
            .take_while(|c| c.is_ascii_alphanumeric() || *c == '_')
            .collect();
        if let Some(method) = method_of(&name)
            && let Some(path) = quoted_argument(&rest[name.len()..])
        {
            routes.insert((method.to_owned(), path));
        }
    }
    routes
}

/// The entries of `llama_server_routes` in the in-app engine, and its WebSocket.
fn served_in_app(source: &str) -> Routes {
    let start = source
        .find("std::vector<route> llama_server_routes(")
        .expect("server_engine.cpp has llama_server_routes");
    let body = &source[start..];
    let body = &body[..body.find("\n}").expect("llama_server_routes ends")];
    let mut routes = Routes::new();
    for line in body.lines() {
        let line = line.trim_start();
        for name in ["get", "post", "del"] {
            if let Some(rest) = line.strip_prefix(name)
                && rest.starts_with("(\"")
                && let Some(path) = quoted_argument(rest)
            {
                routes.insert((method_of(name).unwrap().to_owned(), path));
            }
        }
    }
    if source.contains("segments_of(\"/v1/realtime\")") && source.contains("ws_realtime") {
        routes.insert(("WS".to_owned(), "/v1/realtime".to_owned()));
    }
    routes
}

fn method_of(name: &str) -> Option<&'static str> {
    match name {
        "get" => Some("GET"),
        "post" => Some("POST"),
        "put" => Some("PUT"),
        "del" => Some("DELETE"),
        "ws" => Some("WS"),
        _ => None,
    }
}

/// The string literal that opens a call's arguments: `  ("/path", ...` gives `/path`.
fn quoted_argument(call: &str) -> Option<String> {
    let call = call.trim_start().strip_prefix('(')?.trim_start();
    let call = call.strip_prefix('"')?;
    Some(call[..call.find('"')?].to_owned())
}

fn engine_source() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("native/src/server_engine.cpp")
}

/// `tools/server/server.cpp` of the llama.cpp a host build fetched: `<lib dir>/../src/llama.cpp`.
fn llama_server_source() -> Option<PathBuf> {
    let on_ci = std::env::var("CI").as_deref() == Ok("true");
    let source = std::env::var_os("TURBOLLM_LLAMA_LIB_DIR")
        .filter(|dir| !dir.is_empty())
        .map(|dir| {
            // Relative paths are meant from core/, where cargo is invoked.
            let dir = Path::new(env!("CARGO_MANIFEST_DIR"))
                .join("../..")
                .join(dir);
            dir.join("../src/llama.cpp/tools/server/server.cpp")
        })
        .filter(|path| path.is_file());
    if source.is_none() {
        let reason =
            "TURBOLLM_LLAMA_LIB_DIR must name a host build whose llama.cpp source is beside it";
        assert!(!on_ci, "{reason}: required on CI");
        println!("skipped: {reason}");
    }
    source
}

fn read(path: &Path) -> String {
    std::fs::read_to_string(path).unwrap_or_else(|e| panic!("{}: {e}", path.display()))
}
