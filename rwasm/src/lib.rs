use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, Mac};
use http_body_util::BodyExt;
use sha2::Sha256;
use spin_sdk::http::{IntoResponse, Request, Response};
use spin_sdk::http_service;
use std::time::{SystemTime, UNIX_EPOCH};

const SECRET: &[u8] = b"bachelor-benchmark-secret";

/// Verifies an HS256 JWT (from `Authorization: Bearer` or the request body) and returns its claims.
#[http_service]
async fn handle_rwasm(req: Request) -> anyhow::Result<impl IntoResponse> {
    let bearer = req
        .headers()
        .get("authorization")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix("Bearer "))
        .map(|t| t.trim().to_owned());

    let token = match bearer {
        Some(t) => t,
        None => {
            let body = req
                .into_body()
                .collect()
                .await
                .map_err(|_| anyhow::anyhow!("failed to read request body"))?
                .to_bytes();
            String::from_utf8(body.to_vec())
                .map_err(|_| anyhow::anyhow!("token is not valid utf-8"))?
                .trim()
                .to_owned()
        }
    };

    Ok(match verify_jwt(&token) {
        Ok(claims) => Response::builder()
            .status(200)
            .header("content-type", "application/json")
            .body(claims.to_string()),
        Err(e) => Response::builder()
            .status(401)
            .header("content-type", "text/plain")
            .body(e.to_string()),
    })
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