//! The gateway speaks HTTP/1 over private process pipes. Each connection has
//! its own upstream client and uses Codex's HTTP and WebSocket transports.
use bytes::Bytes;
use codex_http_client::{
    EncodedJsonBody, HttpClient, HttpClientBuilder, HttpClientFactory, OutboundProxyPolicy,
    Request as CodexRequest, RequestBody, RequestCompression,
};
use codex_websocket_client::WebSocketConnector;
use fastwebsockets::{FragmentCollector, Frame as LocalFrame, OpCode, Role, WebSocket};
use futures_util::{SinkExt, StreamExt, TryStreamExt};
use http::{HeaderMap, Method, Request, Response, StatusCode};
use http_body_util::{BodyExt, Full, StreamBody, combinators::UnsyncBoxBody};
use hyper::{
    body::{Frame, Incoming},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::TokioIo;
use std::{env, io};
use tokio::io::{AsyncRead, AsyncWrite};
use tokio_util::task::TaskTracker;
use tungstenite::{
    Message,
    client::IntoClientRequest,
    extensions::{ExtensionsConfig, compression::deflate::DeflateConfig},
    handshake::derive_accept_key,
    protocol::{CloseFrame, WebSocketConfig},
};

type Body = UnsyncBoxBody<Bytes, io::Error>;

fn full(bytes: impl Into<Bytes>) -> Body {
    Full::new(bytes.into())
        .map_err(|never| match never {})
        .boxed_unsync()
}

fn headers_for_peer(headers: &HeaderMap) -> HeaderMap {
    let mut out = headers.clone();
    for value in headers.get_all("connection") {
        if let Ok(value) = value.to_str() {
            for name in value.split(',') {
                out.remove(name.trim());
            }
        }
    }
    for name in [
        "host",
        "connection",
        "upgrade",
        "keep-alive",
        "transfer-encoding",
        "te",
        "trailer",
        "proxy-authorization",
        "proxy-authenticate",
        "proxy-connection",
    ] {
        out.remove(name);
    }
    for name in headers.keys() {
        if name.as_str().starts_with("x-sub2api-") || name.as_str().starts_with("sec-websocket-") {
            out.remove(name);
        }
    }
    out
}

fn allowed(host: &str, method: &Method, path: &str, ws: bool) -> bool {
    let route = match host {
        "api.openai.com" | "gov.api.openai.com" => path.strip_prefix("/v1/"),
        "chatgpt.com" | "gov.chatgpt.com" => path.strip_prefix("/backend-api/codex/"),
        _ => None,
    };
    match (method, route, ws) {
        (&Method::GET, Some("responses" | "realtime"), true)
        | (&Method::GET, Some("models"), false) => true,
        (&Method::GET, Some(route), true) => {
            let id = if matches!(host, "api.openai.com" | "gov.api.openai.com") {
                route.strip_prefix("live/").unwrap_or("")
            } else {
                route
            };
            (id.starts_with("rtc_") || id.starts_with("call_"))
                && id
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
        }
        (
            &Method::POST,
            Some(
                "responses"
                | "responses/compact"
                | "responses/input_tokens"
                | "images/generations"
                | "images/edits"
                | "alpha/search"
                | "realtime/calls",
            ),
            false,
        ) => true,
        (&Method::POST, Some("chat/completions" | "live"), false) => {
            matches!(host, "api.openai.com" | "gov.api.openai.com")
        }
        _ => false,
    }
}

fn from_local(frame: LocalFrame<'_>) -> io::Result<Message> {
    let payload = Bytes::from(Vec::from(frame.payload));
    Ok(match frame.opcode {
        OpCode::Text => Message::Text(payload.try_into().map_err(io::Error::other)?),
        OpCode::Binary => Message::Binary(payload),
        OpCode::Ping => Message::Ping(payload),
        OpCode::Pong => Message::Pong(payload),
        OpCode::Close if payload.is_empty() => Message::Close(None),
        OpCode::Close if payload.len() >= 2 => Message::Close(Some(CloseFrame {
            code: u16::from_be_bytes([payload[0], payload[1]]).into(),
            reason: payload.slice(2..).try_into().map_err(io::Error::other)?,
        })),
        _ => return Err(io::Error::other("invalid local WebSocket frame")),
    })
}

fn to_local(message: Message) -> Option<LocalFrame<'static>> {
    let (code, bytes) = match message {
        Message::Text(s) => (OpCode::Text, Bytes::from(s)),
        Message::Binary(b) => (OpCode::Binary, b),
        Message::Ping(b) => (OpCode::Ping, b),
        Message::Pong(b) => (OpCode::Pong, b),
        Message::Close(frame) => {
            let mut body = Vec::new();
            if let Some(f) = frame {
                body.extend(u16::from(f.code).to_be_bytes());
                body.extend_from_slice(f.reason.as_bytes());
            }
            (OpCode::Close, Bytes::from(body))
        }
        Message::Frame(_) => return None,
    };
    Some(LocalFrame::new(true, code, None, bytes.to_vec().into()))
}

async fn websocket(
    mut req: Request<Incoming>,
    url: String,
    tasks: TaskTracker,
) -> Result<Response<Body>, io::Error> {
    let accept = req
        .headers()
        .get("sec-websocket-key")
        .map(|key| derive_accept_key(key.as_bytes()))
        .ok_or_else(|| io::Error::other("missing WebSocket key"))?;
    let mut upstream = url.into_client_request().map_err(io::Error::other)?;
    upstream
        .headers_mut()
        .extend(headers_for_peer(req.headers()));
    let factory = HttpClientFactory::new(OutboundProxyPolicy::ReqwestDefault);
    let connector = WebSocketConnector::new(&factory).map_err(io::Error::other)?;
    let mut config = WebSocketConfig::default();
    if req.uri().path().ends_with("/responses") {
        let mut extensions = ExtensionsConfig::default();
        extensions.permessage_deflate = Some(DeflateConfig::default());
        config.extensions = extensions;
    }
    let (mut remote, reply) = match connector.connect(upstream, config).await {
        Ok(result) => result,
        Err(tungstenite::Error::Http(reply)) => {
            let (parts, bytes) = reply.into_parts();
            let mut out = Response::new(full(bytes.unwrap_or_default()));
            *out.status_mut() = parts.status;
            *out.headers_mut() = headers_for_peer(&parts.headers);
            return Ok(out);
        }
        Err(_) => return Err(io::Error::other("upstream WebSocket connection failed")),
    };
    let upgraded = hyper::upgrade::on(&mut req);
    tasks.spawn(async move {
        let Ok(io) = upgraded.await else { return };
        // The local hop is uncompressed. Codex negotiates compression and
        // handles masking, fragmentation and control frames on the remote hop.
        let mut link = WebSocket::after_handshake(TokioIo::new(io), Role::Server);
        // Pool health probes need a Pong from the upstream connection.
        link.set_auto_pong(false);
        link.set_auto_close(false);
        let mut local = FragmentCollector::new(link);
        loop {
            tokio::select! {
                next = local.read_frame() => {
                    let Ok(frame) = next else { break };
                    let Ok(message) = from_local(frame) else { break };
                    // Tungstenite acknowledges the upstream's own Ping.
                    if message.is_pong() { continue; }
                    let closing = message.is_close();
                    if remote.send(message).await.is_err() || closing { break; }
                },
                next = remote.next() => {
                    let Some(Ok(message)) = next else { break };
                    let closing = message.is_close();
                    if let Some(frame) = to_local(message) {
                        if local.write_frame(frame).await.is_err() { break; }
                    }
                    if closing { break; }
                },
            }
        }
    });
    let mut out = Response::new(full(Bytes::new()));
    *out.status_mut() = StatusCode::SWITCHING_PROTOCOLS;
    *out.headers_mut() = headers_for_peer(reply.headers());
    let headers = out.headers_mut();
    headers.insert("connection", "upgrade".parse().unwrap());
    headers.insert("upgrade", "websocket".parse().unwrap());
    headers.insert(
        "sec-websocket-accept",
        accept.parse().map_err(io::Error::other)?,
    );
    Ok(out)
}

async fn forward(
    req: Request<Incoming>,
    host: &str,
    base: &str,
    client: HttpClient,
    tasks: TaskTracker,
) -> Result<Response<Body>, io::Error> {
    let ws = req
        .headers()
        .get("upgrade")
        .is_some_and(|v| v.as_bytes().eq_ignore_ascii_case(b"websocket"));
    if !allowed(host, req.method(), req.uri().path(), ws) {
        let mut out = Response::new(full(Bytes::new()));
        *out.status_mut() = StatusCode::NOT_FOUND;
        return Ok(out);
    }
    let path = req
        .uri()
        .path_and_query()
        .ok_or_else(|| io::Error::other("missing request path"))?;
    let url = format!("{base}{path}");
    if ws {
        return websocket(req, url.replacen("http", "ws", 1), tasks).await;
    }
    let (parts, body) = req.into_parts();
    let is_post = parts.method == Method::POST;
    let mut headers = headers_for_peer(&parts.headers);
    let compress = is_post
        && parts.uri.path() == "/backend-api/codex/responses"
        && !headers.contains_key("content-encoding");
    let request = if compress {
        // Use the same JSON preparation and Zstandard implementation as the CLI.
        // RawValue preserves the already-serialized request field order and numbers.
        let json = body.collect().await.map_err(io::Error::other)?.to_bytes();
        let raw: &serde_json::value::RawValue =
            serde_json::from_slice(&json).map_err(io::Error::other)?;
        let mut wire = CodexRequest::new(parts.method.clone(), url.clone())
            .with_compression(RequestCompression::Zstd);
        wire.body = Some(RequestBody::EncodedJson(
            EncodedJsonBody::encode(raw).map_err(io::Error::other)?,
        ));
        let prepared = wire.prepare_body_for_send().map_err(io::Error::other)?;
        headers.remove("content-length");
        headers.extend(prepared.headers);
        client
            .request(parts.method, url)
            .headers(headers)
            .body(prepared.body.unwrap_or_default())
    } else {
        let request = client.request(parts.method, url).headers(headers);
        if is_post {
            request.body_stream(body.into_data_stream())
        } else {
            request
        }
    };
    let response = request
        .send()
        .await
        .map_err(|_| io::Error::other("upstream HTTP request failed"))?;
    let status = response.status();
    let headers = headers_for_peer(response.headers());
    let stream = response
        .bytes_stream()
        .map_ok(Frame::data)
        .map_err(io::Error::other);
    let mut out = Response::new(StreamBody::new(stream).boxed_unsync());
    *out.status_mut() = status;
    *out.headers_mut() = headers;
    Ok(out)
}

async fn serve(
    io: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
    host: String,
    base: String,
) -> io::Result<()> {
    let builder = HttpClientBuilder::new().without_redirects();
    let client = if env::var_os("HTTPS_PROXY").is_some() {
        // The parent supplies exactly one account's chosen egress to this process.
        #[allow(deprecated)]
        builder.build_with_transport_default_proxy()
    } else {
        builder.build_direct()
    }
    .map_err(io::Error::other)?
    .without_request_logging();
    let tasks = TaskTracker::new();
    let session = http1::Builder::new()
        .serve_connection(
            TokioIo::new(io),
            service_fn(|req| forward(req, &host, &base, client.clone(), tasks.clone())),
        )
        .with_upgrades()
        .await;
    tasks.close();
    tasks.wait().await;
    session.map_err(io::Error::other)
}

fn stdout_pipe() -> io::Result<tokio::fs::File> {
    // std::io::Stdout line-buffers binary WebSocket frames. Write directly
    // to a duplicate of the inherited pipe instead.
    #[cfg(unix)]
    let file = {
        use std::os::fd::AsFd;
        std::fs::File::from(io::stdout().as_fd().try_clone_to_owned()?)
    };
    #[cfg(windows)]
    let file = {
        use std::os::windows::io::AsHandle;
        std::fs::File::from(io::stdout().as_handle().try_clone_to_owned()?)
    };
    Ok(tokio::fs::File::from_std(file))
}

fn main() -> io::Result<()> {
    if env::args().nth(1).as_deref() == Some("--platform") {
        let os = os_info::get();
        println!(
            " ({} {}; {}) {}",
            os.os_type(),
            os.version(),
            os.architecture().unwrap_or("unknown"),
            codex_terminal_detection::user_agent()
        );
        return Ok(());
    }
    let host = env::args()
        .nth(1)
        .filter(|h| {
            matches!(
                h.as_str(),
                "api.openai.com" | "chatgpt.com" | "gov.api.openai.com" | "gov.chatgpt.com"
            )
        })
        .ok_or_else(|| io::Error::other("unknown upstream"))?;
    let base = format!("https://{host}");
    let runtime = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()?;
    let session = runtime.block_on(async {
        serve(
            tokio::io::join(tokio::io::stdin(), stdout_pipe()?),
            host,
            base,
        )
        .await
    });
    // An outstanding piped stdin read can block until the parent sees EOF.
    // Closing the process must also wake that parent on transport errors.
    runtime.shutdown_background();
    session
}
