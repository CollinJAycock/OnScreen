//! The TLS settings behind every HTTP request the Rust side makes.
//!
//! Audio streams, downloads, now-playing art and the server probes all go
//! through ureq on rustls with the aws-lc-rs provider. It offers the hybrid
//! post-quantum X25519MLKEM768 group first, so traffic recorded today can't be
//! decrypted once a large quantum computer exists ("harvest now, decrypt
//! later"), and still falls back to X25519, P-256 and P-384 for servers and
//! proxies that don't support it, so nothing that connects today stops
//! connecting. (ureq 2 built its config on rustls' *ring* provider, which has
//! no ML-KEM.)
//!
//! Trust is ureq's default: Mozilla's webpki-roots bundle, TLS 1.2 + 1.3.
//!
//! The webview's own requests go through Chromium (WebView2) or WebKitGTK and
//! are not affected by anything here.
//!
//! Build every agent with [`agent_builder`]. ureq is built without a provider
//! of its own (`rustls-no-provider`), so an agent configured any other way has
//! no crypto to fall back on and panics on its first https:// request instead
//! of quietly going classical. The `every_agent_uses_the_post_quantum_config`
//! test catches one before it ships.

use std::sync::{Arc, LazyLock};

use rustls::crypto::CryptoProvider;
use ureq::config::ConfigBuilder;
use ureq::tls::{RootCerts, TlsConfig, TlsProvider};
use ureq::typestate::AgentScope;

static CRYPTO_PROVIDER: LazyLock<Arc<CryptoProvider>> =
    LazyLock::new(|| Arc::new(rustls::crypto::aws_lc_rs::default_provider()));

/// The shared crypto provider: aws-lc-rs with rustls' `prefer-post-quantum`
/// group order.
pub fn crypto_provider() -> Arc<CryptoProvider> {
    CRYPTO_PROVIDER.clone()
}

/// rustls with [`crypto_provider`] and the webpki-roots bundle. Each agent
/// builds its rustls client config from this once, on its first https://
/// request, and reuses it (and its session-resumption cache) after that.
pub fn tls_config() -> TlsConfig {
    TlsConfig::builder()
        .provider(TlsProvider::Rustls)
        .root_certs(RootCerts::WebPki)
        .unversioned_rustls_crypto_provider(crypto_provider())
        .build()
}

/// Every ureq agent in the app starts here; finish it with
/// `.build().new_agent()`.
pub fn agent_builder() -> ConfigBuilder<AgentScope> {
    ureq::Agent::config_builder().tls_config(tls_config())
}

#[cfg(test)]
mod tests {
    use super::*;
    use rustls::NamedGroup;

    fn offered_groups() -> Vec<NamedGroup> {
        crypto_provider().kx_groups.iter().map(|g| g.name()).collect()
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

    #[test]
    fn agents_get_the_shared_provider_and_the_default_roots() {
        let config = agent_builder().build();
        let tls = config.tls_config();
        assert_eq!(tls.provider(), TlsProvider::Rustls);
        assert!(matches!(tls.root_certs(), RootCerts::WebPki));
        assert!(!tls.disable_verification());
        let provider = tls
            .unversioned_rustls_crypto_provider()
            .as_ref()
            .expect("the agent carries our crypto provider");
        assert!(Arc::ptr_eq(provider, &crypto_provider()));
    }

    /// Fails when an agent is built outside [`agent_builder`]: with no
    /// provider of ureq's own, its first https:// request would panic.
    #[test]
    fn every_agent_uses_the_post_quantum_config() {
        const BYPASSES: &[&str] = &[
            "Agent::config_builder(",
            "Agent::new_with_defaults(",
            "Agent::new_with_config(",
            "Config::builder(",
            "TlsConfig::builder(",
            "ureq::agent(",
            "ureq::get(",
            "ureq::post(",
            "ureq::put(",
            "ureq::patch(",
            "ureq::delete(",
            "ureq::head(",
            "ureq::options(",
            "ureq::trace(",
            "ureq::connect(",
            "ureq::run(",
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
            .new_agent()
            .get("https://cloudflare.com/cdn-cgi/trace")
            .call()
            .expect("request")
            .into_body()
            .read_to_string()
            .expect("body");
        assert!(body.lines().any(|l| l == "kex=X25519MLKEM768"), "trace:\n{body}");
    }
}
