---
name: pq-crypto
description: >-
  Steers every cryptography decision to algorithms that survive the December 2026 NSA advisory
  (elliptic curves other than P-384/P-521, such as P-256, X25519, Ed25519, secp256k1 and pairing
  curves, treated as weakened) and quantum attacks: CNSA 2.0 level (ML-KEM-1024, ML-DSA-87,
  AES-256, SHA-384) wherever both ends support it, the best hybrid otherwise. Use whenever work
  chooses, writes, configures or reviews crypto: key exchange, KEM/HPKE, encryption at rest or
  in transit, TLS/mTLS/SSH/VPN settings, certificates/PKI/ACME, signatures (code, commits,
  releases, updates, webhooks), JWT/JOSE/COSE, hashes, MAC/KDF, password hashing and storage,
  tokens and API keys, randomness, key rotation, or code importing a crypto library
  (chiffrement, signature, clé, certificat, mot de passe, hachage).
---

# Crypto choices after the NSA advisory, ready for quantum

State as of **2026-12-15**. Versions and dates move: before a choice hinges on one, check
[references/sources.md](references/sources.md) and re-verify at the source. Exact APIs and
config strings per language and tool: [references/ecosystems.md](references/ecosystems.md).

## Threat model

- **Likely classical break of 256-bit ECC.**
  - The NSA advisory (2026-12-01) asks for an "immediate transition to post-quantum
    cryptography".
  - It flags ECDH/ECDSA on every curve other than P-384/P-521, all EdDSA, pairing-based
    cryptography, DSA and deprecated DH groups.
  - Valsorda's reading (2026-12-02): P-256, X25519 and Ed25519 are "likely broken or
    significantly weaker"; the attack is classical, and attacks may improve within weeks.
  - The joint ONCD/NSA/CISA statement says the advances "do not present an immediate and
    widespread threat":
    costly today, not impossible.
  - *Inference:* secp256k1, brainpoolP256r1, SM2 and BLS12-381/BN254 (group order ≤ 256 bits)
    are likely broken too, not merely flagged.
- **RSA is not named.** RSA-3072+ and P-384 are the interim; RSA-2048 is a legacy last resort.
- **Quantum: harvest now, decrypt later.** Anything protected by a classical key exchange
  today can be decrypted later. So **key exchange migrates first**.
  - Authentication is urgent too: a classical break makes P-256/Ed25519 signatures forgeable
    now (Valsorda: "PQ auth also went from a later thing to a now thing").
  - Rotate those signing keys in the same pass. Authentication is secure only once no
    vulnerable trust anchor remains.
- **Symmetric primitives and hashes are not implicated.** ≥128-bit symmetric and hash
  primitives stay acceptable (NIST IR 8547). CNSA 2.0 still asks for AES-256 and SHA-384/512,
  so they are the defaults.

## The ladder: propose the highest rung both ends support today

Name the rung and the reason, and the trigger to climb (e.g. "ML-DSA leaf certificates once
Merkle Tree Certificates ship"). The user may choose a lower rung: explain the trade-off, do
not refuse. A downgrade is explicit and written down (code comment, ADR, PR text).

| Rung | Key establishment | Signatures | Symmetric, hash |
|---|---|---|---|
| **L1 CNSA 2.0** | ML-KEM-1024; hybrid SecP384r1MLKEM1024 (TLS), MLKEM1024-P384 (HPKE) | ML-DSA-87; composite ML-DSA-87 + P-384 (RFC 10073); LMS/XMSS single-tree for firmware | AES-256-GCM, SHA-384/512, HMAC-SHA-384, HKDF-SHA-384 |
| **L2 interoperable hybrid** | X25519MLKEM768 (TLS, the only group browsers negotiate); X-Wing = MLKEM768-X25519 (HPKE, age, libsodium) | ML-DSA-65, alone or composite; `ssh-mldsa44-ed25519` | ChaCha20-Poly1305 / XChaCha20-Poly1305 without AES-NI; SHA-256, SHA3, BLAKE2b/3 |
| **L3 classical interim** — only where nothing post-quantum exists | ECDH P-384 | ECDSA P-384; RSA-3072+ (PSS) | — |
| **Flag** | ECDH on any curve but P-384/P-521, alone (X25519, X448, P-256, brainpool); FFDH < 3072; RSA key transport | EdDSA (Ed25519, Ed448) or ECDSA on any curve but P-384/P-521, alone (P-256, secp256k1); DSA; BLS; new RSA < 3072 | MD5, SHA-1, DES/3DES, RC4, ECB; CBC/CTR without encrypt-then-MAC |

**Why hybrids are fine despite X25519 or Ed25519 inside them.**
- A hybrid KEM stays secure while **either** half holds, so ML-KEM carries it.
- A composite signature verifies **both** halves, so it cannot be forged unless both break.
- That holds only with **fresh component keys**: never put an existing key inside a
  composite, and never use a component alone (RFC 10073 §5.3).
- The 256-bit curve is a hedge, not a dependency.
- Prefer P-384 hybrids where offered: their classical half is still trusted.

## By use case

### TLS

- **Both ends yours** (internal APIs, service mesh, mTLS): **L1**.
  - Enable SecP384r1MLKEM1024, or pure MLKEM1024 where policy wants pure.
  - TLS 1.3 only: no post-quantum group exists in TLS 1.2.
  - If every peer is yours and updated, restrict to L1 groups. Otherwise keep X25519MLKEM768
    as the fallback.
  - **Listing L1 is not getting L1.** Each stack picks by its own rules: which key shares the
    client sent, server tuples, an order that Go ignores. The recipes per stack are in
    ecosystems.md.
  - **Measure the negotiated group; never infer it from the config.**
    - OpenSSL ≥ 3.5: `openssl s_client -connect host:443 </dev/null` prints
      `Negotiated TLS1.3 group:`, or `Peer Temp Key:` for a classical group.
    - Go: `conn.ConnectionState().CurveID`.
    - Node: `socket.getEphemeralKeyInfo()`.
  - In Go, the `go` line of `go.mod` (`go.work` in a workspace) sets which hybrids are on by
    default. A `godebug` line or `//go:debug` directive (`tlsmlkem=0` or `default=go1.23`), or
    `GODEBUG=tlsmlkem=0` at run time, turns off every default hybrid. On 1.27, an explicit
    `CurvePreferences` still enables the ones it lists. `default=` is ignored in the `GODEBUG`
    variable.
- **Browser-facing**: L2 is what clients negotiate (X25519MLKEM768).
  - Give SecP384r1MLKEM1024 its own first tier for capable clients.
  - Put P-384 ahead of X25519 for clients without a post-quantum group:
    `?SecP384r1MLKEM1024/?X25519MLKEM768/secp384r1/X25519` (OpenSSL ≥ 3.5; a Go server
    ignores order, see ecosystems.md).
- Never ship a group list that drops the hybrids (a hard-coded `X25519:P-256`, say).
- **Never disable peer verification**, which voids every choice above: `InsecureSkipVerify`,
  `verify=False`, `rejectUnauthorized: false`, `CERT_NONE`, `StrictHostKeyChecking no`,
  `UserKnownHostsFile /dev/null`,
  `ssh.InsecureIgnoreHostKey`.

### Key encapsulation, HPKE, envelopes, files, end-to-end

- **L1**: HPKE MLKEM1024-P384, or ML-KEM-1024 + HKDF-SHA-384 + AES-256-GCM.
- **L2**: X-Wing.
- Never X25519, NaCl `box` or ECIES alone, nor RSA-OAEP, in a new design.
- **Long-lived secrets wrapped under a classical key exchange**:
  - re-wrap them now, **and rotate the secret itself** wherever a classically wrapped copy may
    persist (git history, backups, recorded traffic);
  - re-wrapping protects new copies, not those already taken.
- **age**: `mlkem768x25519` recipients (L2; no ML-KEM-1024 recipient exists).
- **OpenPGP** (RFC 9980): L1 is ML-KEM-1024+X448 and ML-DSA-87+Ed448, through Sequoia.
- **GnuPG 2.5**:
  - it encrypts post-quantum with LibrePGP Kyber (v5 keys), which RFC 9980 implementations
    do not read;
  - RFC 9980 data needs `--allow-9980` (2.5.24);
  - it does not sign post-quantum yet.

### Signatures and PKI

- **Symmetric first when it fits** (webhooks, service-to-service calls, internal tokens):
  - if each verifier can hold its own secret, HMAC-SHA-384 under a random key per recipient
    (≥ 48 bytes) is L1, small and quantum-safe;
  - sign a versioned header plus an id, a timestamp and the raw body; reject stale or replayed
    messages;
  - choose a signature only when one key must serve many verifiers, or when the signer must
    be provable to third parties.
- **Private PKI, internal tokens, artifacts you verify yourself**: **L1** ML-DSA-87.
  - Standards: X.509 RFC 9881; JOSE/COSE `ML-DSA-87`, RFC 9964.
  - Composite with P-384, with fresh keys, when a classical hedge is wanted.
- **WebPKI**: no public CA issues ML-DSA certificates. Chrome and Mozilla move to Merkle Tree
  Certificates (early 2027).
  - Until then, **L3**: P-384 or RSA-3072 keys as the ACME default. Rotate once MTC ships.
  - CA keys on P-256 are distrusted from **2027-03-15**.
- **Firmware and boot chains**: LMS/XMSS (stateful: state never reused, managed in an HSM), or
  ML-DSA-87.
- **SLH-DSA (FIPS 205)**: hash-only and conservative, for long-lived roots **outside CNSA
  scope** (CNSA 2.0 does not approve it). Signatures run from 7.8 KB (128s) to 49.9 KB (256f).
- **Git and release signing**:
  - OpenPGP RSA-4096 or P-384 until GnuPG signs post-quantum.
  - SSH signing with `ssh-mldsa44-ed25519` (L2) where every verifier runs OpenSSH ≥ 10.6.
- **WebAuthn/passkeys**: the relying party picks the algorithms (`pubKeyCredParams`), so they
  are not imposed.
  - Offer ES384 (COSE -35) and ES512 (-36) first, and ML-DSA-87 (-50) where authenticators ship
    it.
  - Accept RS256 (-257) only with a key of ≥ 3072 bits, checked at registration.
  - ES256 (-7) and EdDSA (-8) are a downgrade: many platform authenticators sign ES256 only, so
    refusing them excludes those users. Refuse them by default; accepting them is the
    operator's recorded choice.
- **JWT**:
  - `ML-DSA-87`/`ML-DSA-65` when issuer and verifiers support RFC 9964.
  - Otherwise `PS384`/`ES384` on RSA-3072+/P-384.
  - Or HMAC `HS384`/`HS512` when the verifier may hold the key, with a random secret at least
    as long as the hash (48/64 bytes, RFC 7518 §3.2).
  - Never `none`, ES256, EdDSA or ES256K in a new issuer. Pin `alg` on the verifier.
- **Size limits** (4 KB cookie, headers, QR codes, UDP):
  - ML-DSA-87 signs in 4627 B, ML-DSA-65 in 3309 B, ML-DSA-44 in 2420 B.
  - Keep the signed object server-side behind an opaque reference, or use an HMAC session
    token, or drop a rung and say so.

### SSH

- **OpenSSH ≥ 10.6**: key exchange `mlkem768x25519-sha256` (default since OpenSSH 10.0); host
  and user keys `ssh-mldsa44-ed25519`.
- **Rotate** `ssh-ed25519` and `ecdsa-sha2-nistp256` keys.
- **Older peers** (interim):
  - OpenSSH 9.9 already offers `mlkem768x25519-sha256`; 9.0–9.8 offer
    `sntrup761x25519-sha512@openssh.com`.
  - **The client's order picks the key exchange** (RFC 4253 §7.1). Put the hybrids first in
    client configs: a server's order changes nothing.
  - OpenSSH 8.9 offers sntrup761 after its classical methods. Against a server that keeps a
    classical method, it negotiates classical.
  - keys `ecdsa-sha2-nistp384` (`ssh-keygen -t ecdsa -b 384`), or `rsa-sha2-512` on keys
    ≥ 3072 bits.
- **L1** where an implementation ships it: `mlkem1024nistp384-sha384` (RFC 10042). Not in
  OpenSSH releases yet.

### Symmetric, hash, MAC, KDF

- **AEAD**:
  - AES-256-GCM. **A (key, nonce) pair never repeats.**
    - No fixed, zero or data-derived nonce (row id, record hash).
    - A counter only if it is persisted and owned by one writer per key.
  - At most 2^32 messages per key under random 96-bit nonces. Beyond that: XChaCha20-Poly1305,
    AES-256-GCM-SIV, or a fresh key per object.
  - Bind the context (table, column, row id) as associated data.
- **Without an AEAD**: encrypt-then-MAC only.
  - The MAC covers an unambiguous encoding of the header (algorithm id, context), the IV and
    the ciphertext, with each field length-prefixed.
  - It uses a separate key and is checked before decrypting.
- **Hash**:
  - SHA-384/512 by default.
  - SHA-256, SHA3, BLAKE2b and BLAKE3 are acceptable outside CNSA scope.
  - MD5 and SHA-1 have no new security use. HMAC-SHA-1 imposed by TOTP/HOTP falls under rule 2.
- **MAC**: HMAC-SHA-384/512 or KMAC256, compared in constant time.
- **KDF**: HKDF-SHA-384, one `info` label per derived key.

### Passwords

Quantum gives at most a quadratic speed-up here; the cost parameters dominate.

- **Argon2id**:
  - PHC string `$argon2id$v=19$m=…,t=…,p=…$salt$hash`, 16-byte random salt, 32-byte tag.
  - Parameters: RFC 9106 gives m=2 GiB, t=1, p=4, or m=64 MiB, t=3, p=4. OWASP's floor is
    m=19 MiB, t=2, p=1.
  - Memory is per hash: m × concurrent logins must fit in RAM.
  - Tune to the server budget (~0.5 s), keep the parameters inside each hash, and **rehash on
    login** when they rise.
- **Pepper**: HMAC-SHA-384 under a versioned key held in a KMS or secret store, applied
  before Argon2id.
- **Acceptable**: scrypt N=2^17, r=8, p=1. It needs 128 MiB: raise the library's memory cap
  (Python `maxmem=2**28`), never lower N.
- **Legacy only**:
  - bcrypt, cost ≥ 12. It truncates input at 72 bytes and stops at a NUL byte: if kept,
    pre-hash with HMAC-SHA-384 under the pepper and base64-encode the result before bcrypt.
  - PBKDF2-HMAC-SHA-512 ≥ 220 000 iterations (SHA-256 ≥ 600 000), and only when FIPS forces it.
- **Password → encryption key**: Argon2id, then HKDF.
- **Never**: a fast hash, no salt, or reversible encryption of passwords.

### Randomness, tokens, keys

- **OS CSPRNG only**: Go `crypto/rand`, Python `secrets`, Node
  `crypto.randomBytes`/`getRandomValues`, Rust `getrandom`/`OsRng`.
  - Never `math/rand`, `random` or `Math.random`.
- **Tokens and API keys**: ≥ 128 bits of entropy, 256 for long-lived secrets.
  - Store only a hash of them; SHA-256/384 suffices for high-entropy tokens.

## Rules

1. **New code never introduces EdDSA, or ECDH/ECDSA on a curve other than P-384/P-521, alone**
   (only inside a hybrid or composite).
   - The one exception: a classical fallback (TLS group list, SSH `KexAlgorithms`), kept only
     while peers with no hybrid at all remain.
     - Make it P-384 only: `secp384r1`, `ecdh-sha2-nistp384`.
     - Measure what real peers negotiate: a classical entry can win against peers that do
       support a hybrid. In SSH the client's order decides; a Go server takes any group the
       client sent a share for.
     - Say so, and drop the fallback once those peers are gone.
   - Existing uses:
   - report each with the rung to move to;
   - never change a wire format or key type silently: propose the migration (accept both,
     then switch).
2. **Protocol-imposed choices**:
   - which: Web Push, whose VAPID and RFC 8291 payload
     encryption are both ECDH/ECDSA P-256 (put only an opaque id in the payload); a forge's
     App JWT (RS256); mobile push; TOTP/HOTP (HMAC-SHA-1, which authenticator apps expect);
   - what to do: say so, isolate them behind one function, track them, and migrate when the
     protocol does.
3. **Agility**:
   - store an algorithm identifier with every ciphertext, signature and hash;
   - keep keys rotatable and certificates short-lived ("make sure you can update things",
     Valsorda).
4. **Vetted implementations only**:
   - the standard library, OpenSSL ≥ 3.5, AWS-LC, BoringSSL, Tink, pyca/cryptography, the
     JDK, .NET — never a homemade primitive;
   - flag unaudited post-quantum libraries before relying on them: `@noble/post-quantum`,
     pre-1.0 RustCrypto `ml-kem`/`ml-dsa`/`slh-dsa`, liboqs.
5. **FIPS 140-3 scope**: check that the validated module covers ML-KEM and ML-DSA (Go's v1.0.0
   module has no ML-DSA).

## Inventory for a review

Find what to flag, then judge each hit by its context. A test vector, a hybrid name such as
X25519MLKEM768, or the classical fallback of rule 1 is not a finding. Drop the `vendor` exclusion when auditing dependencies.

```sh
rg -n -i -g '!{vendor,third_party,node_modules}/**' -g '!*.{sum,lock}' -g '!*-lock.*' 'ed25519|ed448|x25519|x448|curve(25519|448)|secp256k1|k256::|secp256r1|prime256v1|brainpool|p-?256([^0-9]|$)|ecdsa_?256|ecdsa[-_]?(with[-_]?)?sha[-_]?256|sha256_?with_?ecdsa|(^|[^a])es256k?([^0-9]|$)|eddsa|bls12|bn254|(^|[^a-z])nacl([^a-z]|$)|sodium|crypto_(box|sign|kx|scalarmult)|sealed_?box|(^|[^a-z])xdh([^a-z]|$)|ec_?256|initialize\(256\)|ssh_host_ecdsa_key|-t\s*ecdsa' .
rg -n -i -g '!{vendor,third_party,node_modules}/**' -g '!*.{sum,lock}' -g '!*-lock.*' 'md5|sha-?1([^0-9]|$)|(?-i:\bDES\b)|3des|desede|des3|tripledes|des[-_]ede|\bdes\.|rc4|arc(four|4)|(^|[^a-z0-9])(ecb|cbc)([^a-z0-9]|$)|_(ecb|cbc)|aes\d+(ecb|cbc)|newcbc|cbc(enc|dec)|[-_/.]ctr([^a-z]|$)|newctr|[-_/.](ofb|cfb)([^a-z]|$)|pkcs1(v15|_v1_5|_?padding)|encryptionpadding\.pkcs1|getinstance\("(aes|rsa|desede|des)"\)|((^|[^a-z])rsa|genrsa|key_?size|modulus_?length|initialize).{0,40}(512|768|1024|1536|2048)([^0-9]|$)|bcrypt|pbkdf2|math/rand|math\.random|\brandom\.(random|randint|randrange|choices?|getrandbits|sample|shuffle|uniform)\b|new (java\.util\.)?random\(|\bs?rand\(|mt_rand|smallrng|seed_from_u64|threadlocalrandom|\b(from|import)\s+random\b' .
rg -n -i -g '!{vendor,third_party,node_modules}/**' -g '!*.{sum,lock}' -g '!*-lock.*' 'CurvePreferences|ssl_ecdh_curve|ecdhCurve|set1?_(groups|curves)|(?-i:(^|\s)(Groups|Curves)\s*=)|conf_?command\s+(groups|curves)|namedGroups|KexAlgorithms|HostKeyAlgorithms|PubkeyAccepted(Algorithms|KeyTypes)|CASignatureAlgorithms|InsecureSkipVerify|InsecureIgnoreHostKey|verify\s*=\s*False|verify_signature|CERT_NONE|rejectUnauthorized|TLS_REJECT_UNAUTHORIZED|VERIFY_NONE|ValidationCallback|StrictHostKeyChecking.{1,12}(no|off|false)\b|UserKnownHostsFile.{1,12}(/dev/null|\bnul\b)|AutoAddPolicy|host_key_checking\W{1,4}false|ssl_verify\s+off|VersionTLS1[01]|TLSv1(\.[01]|_[01])?([^._0-9]|_[a-z]|$)|TLS1(_1)?_VERSION|(SslProtocols|SecurityProtocolType)\.(Ssl3|Tls|Tls11)\b|SslVersion::(SSL3|TLS1|TLS1_1)\b|MinProtocol|SECLEVEL|alg.{0,6}none|(^\s*godebug|//go:debug)\s|tls(mlkem|secpmlkem|kyber|kex|auth|demote256ecc)\s*=' .
rg -n '^go 1\.(1[0-9]|2[0-5])\b' --glob go.mod --glob go.work .
```

**An empty result proves nothing about defaults.**
- `ssh-keygen` without `-t` makes Ed25519; `-t ecdsa` makes P-256 unless given `-b 384`.
- Java `Cipher.getInstance("AES")` is ECB, and `"RSA"` is PKCS#1 v1.5.
- A Go module whose `go` line predates 1.24/1.26, or that sets `tlsmlkem=0` or
  `godebug default=go1.2x`, runs without the default hybrids.

Open every key-generation site and every TLS/SSH configuration.
