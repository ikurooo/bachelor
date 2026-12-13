use std::io::Write;

use flate2::Compression;
use flate2::write::GzEncoder;
use http_body_util::BodyExt;
use spin_sdk::http::{IntoResponse, Request, Response};
use spin_sdk::http_service;

/// Gzip-compresses the request body and returns the compressed bytes as hex.
#[http_service]
async fn handle_rwasm(req: Request) -> anyhow::Result<impl IntoResponse> {
    let message = req
        .into_body()
        .collect()
        .await
        .map_err(|_| anyhow::anyhow!("failed to read request body"))?
        .to_bytes();

    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder.write_all(&message)?;
    let compressed = encoder.finish()?;
    let hex: String = compressed.iter().map(|b| format!("{b:02x}")).collect();

    Ok(Response::builder()
        .status(200)
        .header("content-type", "text/plain")
        .body(hex))
}