use aes_gcm::aead::Aead;
use aes_gcm::{Aes256Gcm, KeyInit, Nonce};
use axum::{
    Router,
    body::to_bytes,
    extract::Request,
    http::{StatusCode, header},
    response::IntoResponse,
    routing::any,
};

const KEY: [u8; 32] = [0x42; 32];
const NONCE: [u8; 12] = [0x24; 12];

#[tokio::main]
async fn main() {
    let app = Router::new().fallback(any(handle_hello_rust));
    let listener = tokio::net::TcpListener::bind("0.0.0.0:3000")
        .await
        .unwrap();

    println!("Listening on http://{}", listener.local_addr().unwrap());
    axum::serve(listener, app).await.unwrap();
}

/// Encrypts the request body with AES-256-GCM and returns the ciphertext as hex.
async fn handle_hello_rust(req: Request) -> Result<impl IntoResponse, (StatusCode, String)> {
    let message = to_bytes(req.into_body(), usize::MAX)
        .await
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "failed to read request body".to_string()))?;

    let cipher = Aes256Gcm::new_from_slice(&KEY)
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "invalid key".to_string()))?;
    let ciphertext = cipher
        .encrypt(Nonce::from_slice(&NONCE), message.as_ref())
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "encryption failed".to_string()))?;
    let hex: String = ciphertext.iter().map(|b| format!("{b:02x}")).collect();

    Ok((StatusCode::OK, [(header::CONTENT_TYPE, "text/plain")], hex))
}