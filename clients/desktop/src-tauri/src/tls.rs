//! The TLS client config behind every HTTP request the Rust side makes.
//!
//! ureq 2 builds its default config on rustls' *ring* provider, and ring has no
//! ML-KEM, so audio streams, downloads, now-playing art and the server probes
//! all negotiated a classical X25519 key exchange. Traffic recorded today could
//! then be decrypted once a large quantum computer exists ("harvest now,
//! decrypt later"). This config uses the aws-lc-rs provider instead. It offers
//! the hybrid X25519MLKEM768 group first and still falls back to X25519, P-256
//! and P-384 for servers and proxies that don't support it, so nothing that
//! connects today stops connecting.
//!
//! Trust is unchanged from ureq's default: the same webpki-roots bundle (ureq's
//! webpki-roots 0.26 re-exports 1.x) and the same TLS 1.2 + 1.3.
//!
//! The webview's own requests go through Chromium (WebView2) or WebKitGTK and
//! are not affected by anything here.
//!
//! Build every agent with [`agent_builder`]. A bare `ureq::AgentBuilder::new()`
//! or `ureq::get(..)` silently goes back to the ring default, and the
//! `every_agent_uses_the_post_quantum_config` test fails if one appears.

use std::sync::{Arc, LazyLock};

static CLIENT_CONFIG: LazyLock<Arc<rustls::ClientConfig>> = LazyLock::new(|| {
    let roots = rustls::RootCertStore {
        roots: webpki_roots::TLS_SERVER_ROOTS.to_vec(),
    };
    // builder_with_provider, not builder(): ureq turns on rustls' `ring`
    // feature and we turn on `aws_lc_rs`, so there is no unambiguous
    // process-wide default provider and builder() would panic.
    let config = rustls::ClientConfig::builder_with_provider(Arc::new(
        rustls::crypto::aws_lc_rs::default_provider(),
    ))
    .with_protocol_versions(&[&rustls::version::TLS12, &rustls::version::TLS13])
    .expect("the aws-lc-rs default provider supports TLS 1.2 and 1.3")
    .with_root_certificates(roots)
    .with_no_client_auth();
    Arc::new(config)
});

/// The shared client config. It is built once, and every agent reuses it, so
/// they share rustls' session-resumption cache too.
pub fn client_config() -> Arc<rustls::ClientConfig> {
    CLIENT_CONFIG.clone()
}

/// Every ureq agent in the app starts here.
pub fn agent_builder() -> ureq::AgentBuilder {
    ureq::AgentBuilder::new().tls_config(client_config())
}

#[cfg(test)]
mod tests {
    use super::*;
    use rustls::NamedGroup;

    fn offered_groups() -> Vec<NamedGroup> {
        client_config()
            .crypto_provider()
            .kx_groups
            .iter()
            .map(|g| g.name())
            .collect()
    }

    #[test]
    fn offers_hybrid_post_quantum_key_exchange_first() {
        // The first group is the one the client sends a key share for, so it is
        // what a supporting server picks without an extra round trip.
        assert_eq!(
            offered_groups().first(),
            Some(&NamedGroup::X25519MLKEM768),
            "offered groups: {:?}",
            offered_groups()
        );
    }

    #[test]
    fn keeps_classical_fallback_for_servers_without_ml_kem() {
        let groups = offered_groups();
        for g in [NamedGroup::X25519, NamedGroup::secp256r1, NamedGroup::secp384r1] {
            assert!(groups.contains(&g), "{g:?} missing from {groups:?}");
        }
    }

    /// Fails when an agent is built outside [`agent_builder`]: ureq's own
    /// default config would quietly put that request back on classical-only
    /// key exchange.
    #[test]
    fn every_agent_uses_the_post_quantum_config() {
        const BYPASSES: &[&str] = &[
            "AgentBuilder::new(",
            "ureq::agent(",
            "ureq::request(",
            "ureq::request_url(",
            "ureq::get(",
            "ureq::post(",
            "ureq::put(",
            "ureq::patch(",
            "ureq::delete(",
            "ureq::head(",
        ];
        let src = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut offenders = Vec::new();
        let mut stack = vec![src];
        while let Some(dir) = stack.pop() {
            for entry in std::fs::read_dir(&dir).expect("read src dir") {
                let path = entry.expect("dir entry").path();
                if path.is_dir() {
                    stack.push(path);
                    continue;
                }
                if path.extension().is_none_or(|e| e != "rs") || path.ends_with("tls.rs") {
                    continue;
                }
                let text = std::fs::read_to_string(&path).expect("read source file");
                for (i, line) in text.lines().enumerate() {
                    if BYPASSES.iter().any(|b| line.contains(b)) {
                        offenders.push(format!("{}:{}: {}", path.display(), i + 1, line.trim()));
                    }
                }
            }
        }
        assert!(
            offenders.is_empty(),
            "build ureq agents with crate::tls::agent_builder():\n{}",
            offenders.join("\n")
        );
    }

    /// Live check against a real post-quantum server, run by hand after a
    /// rustls, ureq or aws-lc-rs bump:
    ///   cargo test --locked tls::tests::negotiates_ml_kem_with_a_real_server -- --ignored
    /// Cloudflare's trace endpoint echoes the key exchange it negotiated.
    #[test]
    #[ignore = "network"]
    fn negotiates_ml_kem_with_a_real_server() {
        let body = agent_builder()
            .build()
            .get("https://cloudflare.com/cdn-cgi/trace")
            .call()
            .expect("request")
            .into_string()
            .expect("body");
        assert!(body.lines().any(|l| l == "kex=X25519MLKEM768"), "trace:\n{body}");
    }
}
