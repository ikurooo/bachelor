use axum::{
    Router,
    body::to_bytes,
    extract::Request,
    http::{StatusCode, header},
    response::IntoResponse,
    routing::any,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, Mac};
use sha2::Sha256;
use std::time::{SystemTime, UNIX_EPOCH};

const SECRET: &[u8] = b"bachelor-benchmark-secret";

#[tokio::main]
async fn main() {
    let app = Router::new().fallback(any(handle_hello_rust));
    let listener = tokio::net::TcpListener::bind("0.0.0.0:3000")
        .await
        .unwrap();

    println!("Listening on http://{}", listener.local_addr().unwrap());
    axum::serve(listener, app).await.unwrap();
}

/// Verifies an HS256 JWT (from `Authorization: Bearer` or the request body) and returns its claims.
async fn handle_hello_rust(req: Request) -> Result<impl IntoResponse, (StatusCode, String)> {
    let bearer = req
        .headers()
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix("Bearer "))
        .map(|t| t.trim().to_owned());

    let token = match bearer {
        Some(t) => t,
        None => {
            let body = to_bytes(req.into_body(), usize::MAX).await.map_err(|_| {
                (StatusCode::INTERNAL_SERVER_ERROR, "failed to read request body".to_string())
            })?;
            String::from_utf8(body.to_vec())
                .map_err(|_| (StatusCode::BAD_REQUEST, "token is not valid utf-8".to_string()))?
                .trim()
                .to_owned()
        }
    };

    let claims = verify_jwt(&token).map_err(|e| (StatusCode::UNAUTHORIZED, e.to_string()))?;

    Ok((StatusCode::OK, [(header::CONTENT_TYPE, "application/json")], claims.to_string()))
}

fn verify_jwt(token: &str) -> Result<serde_json::Value, &'static str> {
    let mut parts = token.split('.');
    let (Some(h), Some(p), Some(s), None) = (parts.next(), parts.next(), parts.next(), parts.next())
    else {
        return Err("malformed token");
    };

    let header: serde_json::Value =
        serde_json::from_slice(&URL_SAFE_NO_PAD.decode(h).map_err(|_| "invalid header encoding")?)
            .map_err(|_| "invalid header json")?;
    if header.get("alg").and_then(|a| a.as_str()) != Some("HS256") {
        return Err("unsupported alg");
    }

    let signature = URL_SAFE_NO_PAD.decode(s).map_err(|_| "invalid signature encoding")?;
    let mut mac = Hmac::<Sha256>::new_from_slice(SECRET).map_err(|_| "invalid key")?;
    mac.update(&token.as_bytes()[..h.len() + 1 + p.len()]);
    mac.verify_slice(&signature).map_err(|_| "invalid signature")?;

    let claims: serde_json::Value =
        serde_json::from_slice(&URL_SAFE_NO_PAD.decode(p).map_err(|_| "invalid payload encoding")?)
            .map_err(|_| "invalid payload json")?;

    if let Some(exp) = claims.get("exp") {
        let exp = exp.as_u64().ok_or("invalid exp")?;
        let now = SystemTime::now().duration_since(UNIX_EPOCH).map_err(|_| "clock error")?.as_secs();
        if now >= exp {
            return Err("token expired");
        }
    }

    Ok(claims)
}