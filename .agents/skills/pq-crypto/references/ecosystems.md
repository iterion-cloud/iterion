# Ecosystems: versions, APIs, config strings

State as of 2026-12-15. "(reported)" means seen only in secondary sources: confirm before
relying on it. Sources: [sources.md](sources.md).

## Go

- **"On by default" follows the `go` line of `go.mod` (`go.work` in a workspace), then
  `godebug` lines and `//go:debug` directives — not the toolchain.** GODEBUG defaults
  are those of the version the main module declares. A module saying `go 1.23` or lower
  builds with `tlsmlkem=0`: no post-quantum key exchange at all, silently. A module saying
  `go 1.25` or lower builds with `tlssecpmlkem=0`.
  - Fix it by raising the `go` line and removing any `tlsmlkem=0`, `tlssecpmlkem=0` or
    `default=go1.2x` override, or by adding `godebug tlssecpmlkem=1` (and `tlsmlkem=1` below
    `go 1.24`). In a workspace, these go in `go.work`, not `go.mod`.
  - Measured on 1.26.12: `go 1.26` + `godebug tlsmlkem=0` (or `default=go1.23`) negotiates
    CurveP384 between default peers, and an L1-only peer fails.
  - Inventory check: `rg -n '^go 1\.(1[0-9]|2[0-5])\b' --glob go.mod --glob go.work`, plus
    the `godebug`/`//go:debug` pattern of the SKILL inventory.
- **1.24** `crypto/mlkem`:
  - ML-KEM-768/1024 (`mlkem.GenerateKey1024`);
  - TLS `X25519MLKEM768`, on by default from `go 1.24`.
- **1.26**:
  - TLS `SecP256r1MLKEM768` and `SecP384r1MLKEM1024`, on by default from `go 1.26`;
    `GODEBUG=tlssecpmlkem=0` disables them;
  - in 1.26 an explicit `CurvePreferences` can only remove groups, never re-enable one a
    GODEBUG disabled. Measured on 1.26.12 with `go 1.25` in `go.mod`: a client listing only
    `SecP384r1MLKEM1024` fails with `tls: no supported elliptic curves for ECDHE`;
  - `crypto/hpke`: `hpke.MLKEM1024P384()`, `hpke.MLKEM768X25519()` (X-Wing),
    `hpke.MLKEM1024()`, `hpke.MLKEM768()`.
- **1.27** (2026-08-19):
  - `crypto/mldsa` (`mldsa.MLDSA44()`, `MLDSA65()`, `MLDSA87()`);
  - `crypto/x509` ML-DSA keys and signatures;
  - TLS 1.3 signature schemes `tls.MLDSA44/65/87`;
  - `tls.MLKEM1024`, opt-in through `CurvePreferences`;
  - an explicit `CurvePreferences` can enable a hybrid even when `tlsmlkem=0` or
    `tlssecpmlkem=0` is in force;
  - ML-DSA is unavailable under the v1.0.0 FIPS 140-3 module.
- **1.28, backported to 1.26.12 and 1.27.5**:
  - P-384/P-521 move ahead of X25519/P-256; the client sends X25519MLKEM768 + P-384 key
    shares (`tlsdemote256ecc=0` restores the old order);
  - `GODEBUG=tlskex=no256ecc` drops P-256/X25519 except inside hybrids;
  - `tlskex=pq` allows post-quantum key exchange only and disables TLS ≤ 1.2. It still
    allows X25519MLKEM768, which Go then prefers: it forbids classical-only, it does not
    give L1;
  - `tlsauth=no256ecc` refuses P-256/Ed25519 keys;
  - `tlsauth=pq` requires ML-DSA: it panics at startup on Go 1.26 or the v1.0.0 FIPS module.
- **`tls.Config.CurvePreferences`**: list order is ignored. It only enables groups; Go applies
  its own preference (X25519MLKEM768 first), and a Go server favours a post-quantum group, then any
  group, the client sent a share for. To make P-384 the classical fallback, leave X25519 out
  of `CurvePreferences` (or set `GODEBUG=tlskex=no256ecc`).
  - Measured on 1.26.12 (`go 1.26`):
    - two Go peers that both enable SecP384r1MLKEM1024 **and** X25519MLKEM768 negotiate
      X25519MLKEM768 (L2);
    - a peer listing only `tls.SecP384r1MLKEM1024` gets it from a default Go peer, through a
      HelloRetryRequest when it is the server.
  - **L1 between your own services**: list only `tls.SecP384r1MLKEM1024` (+ `tls.MLKEM1024`
    on 1.27) on either side. An L1-only client sends the L1 share, so no retry is needed. An
    L1-only server makes a default client retry. An L1-only side fails with every peer that lacks
    L1: for a client, servers on OpenSSL defaults or Go below `go 1.26`; for a server,
    browsers and older clients.
  - Mixed peers: leave the default (L2 with modern peers).
- **`golang.org/x/crypto`**:
  - `mlkem768x25519-sha256` SSH key exchange, on by default since v0.38.0 when built with
    Go ≥ 1.24 (`ssh/mlkem.go` is `//go:build go1.24`). The exported
    constant `ssh.KeyExchangeMLKEM768X25519` exists since v0.39.0. There is no ML-KEM-1024
    SSH key exchange.
  - **v0.60.0 on Go ≥ 1.27** (not under the v1.0.0 FIPS module): SSH keys
    `ssh.KeyAlgoMLDSA44Ed25519` (`ssh-mldsa44-ed25519`, L2, interoperable with OpenSSH
    10.6) and `ssh.KeyAlgoMLDSA87` (`ssh-mldsa-87`, L1 between x/crypto peers only: OpenSSH
    does not ship it).
  - `argon2.IDKey(pw, salt, t, mKiB, p, 32)`.
- **SLH-DSA**: not in the standard library; `github.com/cloudflare/circl/sign/slhdsa`.

## OpenSSL and forks

- **OpenSSL 3.5 LTS** (2025-04, supported to 2030-04):
  - ML-KEM, ML-DSA, SLH-DSA;
  - TLS hybrids X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024, plus pure `MLKEM1024`;
  - the default list starts `?*X25519MLKEM768 / ?*X25519:?secp256r1 / …`;
  - SecP384r1MLKEM1024 must be listed. One string serves both roles:
    `Groups = ?*SecP384r1MLKEM1024/?*X25519MLKEM768/secp384r1/X25519`.
- **Syntax** (`SSL_CTX_set1_groups_list(3)`):
  - `?` skips a group the build lacks.
  - `/` separates **server-side** preference tuples. A server walks the tuples in order. If
    the client supports a group of an earlier tuple without sending its key share, the server
    answers with a HelloRetryRequest for it. Clients ignore tuples.
  - `*` marks the key shares a **client** sends; servers ignore it. With no `*`, a client
    sends a single share, for the leftmost group.
- **What that string does**:
  - as a server: L1 with capable clients; L2 with browsers, which do not list
    SecP384r1MLKEM1024 and so never trigger the retry; P-384 rather than X25519 for classical
    clients;
  - as a client: it sends both hybrid shares (no retry, ~2.9 KB of shares). A Go server then
    picks X25519MLKEM768 (L2).
- **Client that wants L1 wherever offered**: `?SecP384r1MLKEM1024:?X25519MLKEM768:secp384r1`
  with no `*`.
  - It sends the L1 share only, so L1-capable servers (Go default included) answer with L1.
  - The others answer with a retry to X25519MLKEM768.
- **OpenSSL 3.6** adds LMS verification.
- **AWS-LC**: SecP384r1MLKEM1024, ML-KEM-512/768/1024, ML-DSA-44/65/87.
- **BoringSSL**: X25519MLKEM768 and MLKEM1024; no P-384 hybrid.

## Node.js (all of it needs a build on OpenSSL ≥ 3.5)

- **24.6**: `crypto.generateKeyPairSync('ml-dsa-87')`, with `crypto.sign(null, data, key)`.
- **24.7**:
  - `'ml-kem-1024'` keys with `crypto.encapsulate(pub)` / `crypto.decapsulate(priv, ct)`;
  - `crypto.argon2('argon2id', params, cb)` (release candidate in 24.7.0; current 24.x docs
    carry no stability marker);
  - WebCrypto ML-KEM/ML-DSA.
- **24.8**: SLH-DSA (`'slh-dsa-shake-256s'`, and the other parameter sets).
- **Browsers**: X25519MLKEM768 in TLS (Chrome/Edge 131+, Firefox 132+, Safari 26+).
  ML-KEM/ML-DSA in WebCrypto: Chrome 155 only.
- **`@noble/post-quantum`** (`ml_kem1024`, `ml_dsa87`, `ml_kem1024_p384`): not independently
  audited and not constant-time. Last resort, flagged.

## Python

- **pyca/cryptography**:
  - ≥ 48 on OpenSSL ≥ 3.5: ML-KEM-768/1024 and ML-DSA-44/65/87 under
    `cryptography.hazmat.primitives.asymmetric` (`mlkem`, `mldsa`);
  - ≥ 50: X.509 verification accepts ML-DSA;
  - HPKE with X-Wing and MLKEM1024-P384.
- **argon2-cffi 25.1**: `PasswordHasher()` defaults to `RFC_9106_LOW_MEMORY` (t=3,
  m=64 MiB, p=4).
- **`hashlib.scrypt(pw, salt=salt, n=2**17, r=8, p=1, maxmem=2**28)`**: the default `maxmem`
  rejects N=2^17 with `ValueError`.
- **liboqs-python**: not for production (upstream says so).

## Rust

- **rustls (aws-lc-rs provider)**:
  - default groups X25519MLKEM768, SECP384R1, X25519, SECP256R1;
  - `aws_lc_rs::kx_group::SECP384R1MLKEM1024` from 0.23.49, in `ALL_KX_GROUPS`, not the
    default: add it to the provider's `kx_groups`.
- **RustCrypto** `ml-kem`, `ml-dsa`, `slh-dsa`: pre-1.0. No independent audit (reported).
- **`libcrux-ml-kem`**: formally verified.

## JVM and .NET

- **JDK 24**: ML-KEM (JEP 496) and ML-DSA (JEP 497).
- **JDK 27** (JEP 527; backport to 25.0.5 reported): TLS X25519MLKEM768 on by default; enable
  L1 with `-Djdk.tls.namedGroups=SecP384r1MLKEM1024,X25519MLKEM768,secp384r1` (reported).
- **Bouncy Castle**: ≥ 1.80 for ML-KEM/ML-DSA/SLH-DSA; BCJSSE hybrids from 1.81 (reported).
- **.NET 10**:
  - `MLKem.GenerateKey(MLKemAlgorithm.MLKem1024)` and
    `MLDsa.GenerateKey(MLDsaAlgorithm.MLDsa87)`;
  - `SlhDsa` and `CompositeMLDsa` too, each with a `.IsSupported` check;
  - `CompositeMLDsaAlgorithm` lists the RSA, ECDSA and EdDSA variants, including the L1
    `MLDsa87WithECDsaP384`. Platform support varies, so check `IsAlgorithmSupported`;
  - `SlhDsa` and `CompositeMLDsa` are experimental (SYSLIB5006);
  - all of them need OpenSSL 3.5 or Windows CNG.

## Servers, tools, cloud

- **nginx on OpenSSL ≥ 3.5**: `ssl_ecdh_curve ?SecP384r1MLKEM1024/?X25519MLKEM768/secp384r1/X25519;`.
  - Same server semantics as the OpenSSL string above.
  - An explicit list replaces OpenSSL's default.
- **Caddy ≥ 2.10**: `curves x25519mlkem768` is the only post-quantum option (L2).
- **OpenSSH 10.6**: `ssh-keygen -t mldsa44-ed25519`.
  - Keys from the experimental `@openssh.com` variant (10.4–10.5) must be regenerated.
  - Certificates signed by `mldsa44-ed25519` from 10.6p2.
- **GnuPG 2.5**:
  - post-quantum encryption is LibrePGP Kyber (v5 keys), not RFC 9980;
  - `--allow-9980` (2.5.24) processes RFC 9980 data;
  - no post-quantum signatures (targeted ~mid-2027, reported).
- **Sequoia**: RFC 9980 in full, from sequoia-openpgp 2.4 (reported).
- **age**:
  - ≥ 1.3: `mlkem768x25519` recipients (`age1pq1…`);
  - 1.4 generates post-quantum keys by default.
- **libsodium 1.0.22**:
  - `crypto_kem_*` = X-Wing, `crypto_kem_mlkem768_*`; no ML-KEM-1024, no ML-DSA;
  - `crypto_pwhash` defaults to Argon2id.
- **Tink**: HPKE X-Wing, ML-KEM-768/1024, ML-DSA-87.
- **AWS**:
  - KMS key specs `ML_DSA_87` (signing `ML_DSA_SHAKE_256`) and `ML_KEM_1024`;
  - ALB CNSA 2.0 TLS policies (2026-11);
  - CloudFront: X25519MLKEM768/SecP256r1MLKEM768 only (reported).
- **Google Cloud**:
  - KMS `PQ_SIGN_ML_DSA_87`, `PQ_SIGN_SLH_DSA_SHA2_128S`, `ML_KEM_1024`, `KEM_XWING`
    (software protection level);
  - load balancers: X25519MLKEM768 only.
- **HashiCorp Vault Enterprise**: transit `type=ml-dsa parameter_set=87`. OpenBao: `mldsa-87`.
- **Azure Key Vault**: no post-quantum key type in service.
- **cosign / Sigstore**: ML-DSA experimental only. Sign with P-384 meanwhile.
- **WireGuard**: no post-quantum handshake. Rosenpass adds a PSK (L2-like hedge).
