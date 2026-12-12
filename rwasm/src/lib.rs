use aes_gcm::aead::Aead;
use aes_gcm::{Aes256Gcm, KeyInit, Nonce};
use http_body_util::BodyExt;
use spin_sdk::http::{IntoResponse, Request, Response};
use spin_sdk::http_service;

const KEY: [u8; 32] = [0x42; 32];
const NONCE: [u8; 12] = [0x24; 12];

/// Encrypts the request body with AES-256-GCM and returns the ciphertext as hex.
#[http_service]
async fn handle_rwasm(req: Request) -> anyhow::Result<impl IntoResponse> {
    let message = req
        .into_body()
        .collect()
        .await
        .map_err(|_| anyhow::anyhow!("failed to read request body"))?
        .to_bytes();

    let cipher = Aes256Gcm::new_from_slice(&KEY).map_err(|_| anyhow::anyhow!("invalid key"))?;
    let ciphertext = cipher
        .encrypt(Nonce::from_slice(&NONCE), message.as_ref())
        .map_err(|_| anyhow::anyhow!("encryption failed"))?;
    let hex: String = ciphertext.iter().map(|b| format!("{b:02x}")).collect();

    Ok(Response::builder()
        .status(200)
        .header("content-type", "text/plain")
        .body(hex))
}