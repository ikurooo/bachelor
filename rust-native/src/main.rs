use std::io::Write;

use axum::{
    Router,
    body::to_bytes,
    extract::Request,
    http::{StatusCode, header},
    response::IntoResponse,
    routing::any,
};
use flate2::Compression;
use flate2::write::GzEncoder;

#[tokio::main]
async fn main() {
    let app = Router::new().fallback(any(handle_hello_rust));
    let listener = tokio::net::TcpListener::bind("0.0.0.0:3000")
        .await
        .unwrap();

    println!("Listening on http://{}", listener.local_addr().unwrap());
    axum::serve(listener, app).await.unwrap();
}

/// Gzip-compresses the request body and returns the compressed bytes as hex.
async fn handle_hello_rust(req: Request) -> Result<impl IntoResponse, (StatusCode, String)> {
    let message = to_bytes(req.into_body(), usize::MAX)
        .await
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "failed to read request body".to_string()))?;

    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder
        .write_all(&message)
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "compression failed".to_string()))?;
    let compressed = encoder
        .finish()
        .map_err(|_| (StatusCode::INTERNAL_SERVER_ERROR, "compression failed".to_string()))?;
    let hex: String = compressed.iter().map(|b| format!("{b:02x}")).collect();

    Ok((StatusCode::OK, [(header::CONTENT_TYPE, "text/plain")], hex))
}