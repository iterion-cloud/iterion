# Sources (dated; "(reported)" = secondary only)

## The advisory and its readings

- NSA advisory, 2026-12-01. The PDF answers 403 to automated fetches: its content is checked
  through Valsorda's verbatim quotes, and the identifier "PP-26-4956" is reported —
  https://media.defense.gov/2026/Dec/01/2004039413/-1/-1/0/CSA_Immediate_Actions_Push_Toward_PQC.PDF
  - Flags ECDH/ECDSA on curves other than P-384/P-521, EdDSA, pairings, DSA, deprecated DH.
  - Roots: RSA-3072 or P-384, RSA-2048 for legacy.
  - Hybrid key exchange per RFC 10024.
- F. Valsorda, "What to make of the NSA advisory", 2026-12-02 —
  https://words.filippo.io/nsa-advisory/
- ONCD/NSA/CISA joint statement: the advances "do not present an immediate and widespread
  threat", 2026-12-02. The page
  answers 403 to automated fetches; the quote is checked through Valsorda's post —
  https://www.nsa.gov/Press-Room/Press-Releases-Statements/Press-Release-View/Article/4662453/
- Follow-ups (reported):
  - NCSC (12-02) and BSI (12-03) urge migration;
  - NIST stays confident in FIPS 203/204/205 (12-03);
  - an industry statement calls the flaws classical, with the PQC standards untouched (12-05).
- CIRG on the quantum lattice result: "falls far short" of breaking ML-KEM/ML-DSA, and the
  highest level plus hybrids is still recommended, 2026-11-30 — https://cirg.org/statements/1/

## Standards

- **FIPS 203** ML-KEM, **FIPS 204** ML-DSA, **FIPS 205** SLH-DSA (2024-08).
  **SP 800-208** LMS/XMSS.
- **RFC 10024**, hybrid TLS 1.3 key agreement, 2026-08 — https://www.rfc-editor.org/info/rfc10024/
  - Code points: X25519MLKEM768 0x11EC, SecP256r1MLKEM768 0x11EB, SecP384r1MLKEM1024 0x11ED.
  - Pure ML-KEM in TLS (MLKEM1024 0x0202): draft-ietf-tls-mlkem, approved, no RFC yet
    (reported).
- **X.509**:
  - ML-DSA: RFC 9881 (2025-10);
  - SLH-DSA: RFC 9909 (2025-12);
  - ML-KEM: RFC 9935 (2026-03);
  - composite ML-DSA: RFC 10073 (2026-11), covering ML-DSA-87 + P-384/Ed448/RSA-3072+.
- **JOSE/COSE ML-DSA** (`ML-DSA-44/65/87`, key type AKP): RFC 9964 —
  https://datatracker.ietf.org/doc/rfc9964/
- **Post-quantum HPKE**: draft-ietf-hpke-pq (X-Wing, MLKEM768-P256, MLKEM1024-P384, pure
  ML-KEM), still a draft — https://datatracker.ietf.org/doc/draft-ietf-hpke-pq/
- **SSH post-quantum key exchange** (`mlkem768x25519-sha256`, `mlkem1024nistp384-sha384`):
  RFC 10042 — https://datatracker.ietf.org/doc/html/rfc10042
- **OpenPGP PQC**: RFC 9980 (2026-06) — https://datatracker.ietf.org/doc/rfc9980/
- **Argon2**: RFC 9106 — https://www.rfc-editor.org/rfc/rfc9106.html
- **OWASP Password Storage Cheat Sheet** —
  https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html

## Policy and timelines

- **CNSA 2.0** (NSA CSA 2022 + FAQ):
  - the suite: AES-256, ML-KEM-1024, ML-DSA-87, SHA-384/512, LMS/XMSS single-tree for
    software and firmware;
  - not approved: SLH-DSA, HashML-DSA, FN-DSA (reported, consistent across sources);
  - exclusive use: firmware 2030, networking 2030, web/cloud 2033, operating systems 2033;
  - new NSS acquisitions comply from 2027-01-01.
- **NIST IR 8547** final, 2026-10-27 — https://csrc.nist.gov/pubs/ir/8547/final
  - Quantum-vulnerable public key deprecated after 2030 and disallowed after 2035 (reported).
- **WebPKI**:
  - Chrome: P-256 CA keys distrusted from 2027-03-15; post-quantum authentication through
    Merkle Tree Certificates, not post-quantum X.509 roots —
    https://blog.google/security/keeping-https-connections-safe-in-chrome/ (2026-12-03).
  - Mozilla: same distrust date —
    https://groups.google.com/a/mozilla.org/g/dev-security-policy/c/Hz2eddjL68c
  - Let's Encrypt: P-384 or RSA-3072 recommended as the ACME default; MTC targeted around
    2027-02 — https://letsencrypt.org/2026/12/03/crypto-algorithms
  - CA/Browser Forum: ML-DSA ballot SC-106 dropped (2026-10-22).

## Implementations

- Go release notes:
  - https://go.dev/doc/go1.24
  - https://go.dev/doc/go1.26
  - https://go.dev/doc/go1.27
- Go GODEBUG history (`tlsdemote256ecc`, `tlskex`, `tlsauth`) — https://go.dev/doc/godebug
- OpenSSL 3.5 group-list syntax (`/` tuples, `*` key shares, `?`) —
  https://github.com/openssl/openssl/blob/openssl-3.5/doc/man3/SSL_CTX_set1_curves.pod
  - Built-in default: `TLS_DEFAULT_GROUP_LIST` in `ssl/t1_lib.c` (openssl-3.5 branch).
- `golang.org/x/crypto` v0.60.0, `ssh/mldsa.go` and `ssh/keys.go` —
  https://proxy.golang.org/golang.org/x/crypto/@v/v0.60.0.zip
- Go GODEBUG defaults by `go.mod` line: `src/internal/godebugs/table.go` (`tlsmlkem` changed
  in 1.24, `tlssecpmlkem` in 1.26).
- OpenSSH 10.6, 2026-10-06 — https://www.openssh.org/txt/release-10.6
- Node.js:
  - https://github.com/nodejs/node/releases/tag/v24.7.0
  - https://github.com/nodejs/node/releases/tag/v24.8.0
- pyca/cryptography changelog — https://cryptography.io/en/latest/changelog/
- .NET 10 — https://learn.microsoft.com/en-us/dotnet/core/whats-new/dotnet-10/libraries
- nginx post-quantum — https://blog.nginx.org/blog/pqc-nginx
- AWS-LC — https://github.com/aws/aws-lc/blob/main/crypto/fipsmodule/PQREADME.md
- libsodium 1.0.22 — https://github.com/jedisct1/libsodium/releases/tag/1.0.22-RELEASE
- age — https://github.com/FiloSottile/age/releases
- AWS KMS key specs — https://docs.aws.amazon.com/kms/latest/developerguide/symm-asymm-choose-key-spec.html
- Google Cloud KMS — https://docs.cloud.google.com/kms/docs/algorithms
