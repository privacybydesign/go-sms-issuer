[![Lines of Code](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=ncloc)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Maintainability Rating](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=sqale_rating)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Quality Gate Status](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=alert_status)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Reliability Rating](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=reliability_rating)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Vulnerabilities](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=vulnerabilities)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Code Smells](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=code_smells)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![Technical Debt](https://sonarcloud.io/api/project_badges/measure?project=privacybydesign_go-sms-issuer&metric=sqale_index)](https://sonarcloud.io/summary/new_code?id=privacybydesign_go-sms-issuer)
[![codecov](https://codecov.io/gh/privacybydesign/go-sms-issuer/graph/badge.svg?token=5PQDPHI36L)](https://codecov.io/gh/privacybydesign/go-sms-issuer)

## Generate a JWT keypair
```bash
mkdir -p local-secrets
openssl genrsa 4096 > local-secrets/sms-issuer/priv.pem
openssl rsa -in local-secrets/sms-issuer/priv.pem -pubout > local-secrets/irma-server/pub.pem
```

## Running in Docker Compose
For docker compose the secrets in `local-secrets` will be used. 
DONT USE THE KEYS FROM `local-secrets` IN PRODUCTION!

You can start the containers by running
```bash
docker compose up
```

## Running locally without Docker
You can also run this program locally without Docker. 
For that you can still use the config and secrets from the `local-secrets`.
```bash
# build and setup frontend
pushd frontend
yarn install
./build.sh
popd
cp local-secrets/sms-issuer/config.js frontend/build/assets/config.js

# setup irma server
irma server --no-tls --no-auth=false --port=8088 --config=./local-secrets/irma-config.json


# setup sms issuer
cd backend
go run . --config ../local-secrets/config.json
```

## Configuration
`.env` is the environment file for the frontend.
```env
TURNSTILE_SITE_KEY=
```

`local-secrets/irma-server/config.json` is the configuration file for the SMS issuer.
```json
{
    "requestors": {
        "sms_issuer":  {
            "auth_method": "publickey",
            "key_file": "/config/pub.pem",
            "issue_perms": [
                "irma-demo.sidn-pbdf.mobilenumber"
            ]
        }
    }
}
```

`local-secrets/sms-issuer/config.json` is the configuration file for the SMS issuer.
```json
{
    "server_config": {
        "host": "0.0.0.0",
        "port": 8080
    },
    "jwt_private_key_path": "/secrets/private.pem",
    "issuer_id": "sms_issuer",
    "full_credential": "irma-demo.sidn-pbdf.mobilenumber",
    "attribute": "mobilenumber",
    "sms_templates": {
        "en": "Yivi verification code: %s",
        "nl": "Yivi verificatiecode: %s"
    },
    "sms_backend": "dummy",
    "cm_sms_sender_config": {
        "from": "",
        "api_endpoint": "",
        "product_token": "",
        "reference": ""
    },
    "storage_type": "redis",
    "redis_config": {
        "host": "redis",
        "port": 6379,
        "password": "password",
        "namespace": "sms-issuer"
    },
    "redis_sentinel_config": {
        "sentinel_host": "redis-sentinel",
        "sentinel_port": 26379,
        "sentinel_username": "sentinel_user",
        "password": "password123",
        "master_name": "mymaster",
        "namespace": "sms-issuer"
    },
    "turnstile_backend": "turnstile",
    "turnstile_configuration": {
        "secret_key": "",
        "site_key": "",
        "api_url": "https://challenges.cloudflare.com/turnstile/v0/siteverify"
    },
    "trusted_proxies": ["10.0.0.0/8"]
}
```

`trusted_proxies` is an optional list of CIDR ranges (or bare IPs) of reverse
proxies allowed to set the `X-Real-IP` header used for rate limiting. When a
request's direct peer is not in one of these ranges the header is ignored and
the peer address is used, so a client cannot spoof its rate-limit key. Leave it
empty (or omit it) when the service is exposed directly without a proxy.

### Embedded ALTCHA proof of work

The embedded endpoint (`/api/embedded/send`) is called directly by the Yivi app
and has no Turnstile captcha. An optional [ALTCHA](https://altcha.org) v2
proof of work can gate it so automated bulk requests are more expensive. It is
disabled by default; existing configs and clients keep working unchanged.

```json
"altcha_backend": "enforced",
"altcha_config": {
    "secret": "<long random string>",
    "cost": 10000,
    "key_prefix_length": 1,
    "ttl_seconds": 300
}
```

`altcha_backend` selects the rollout state:

- `disabled` (or omitted): no challenge is handed out (`GET
  /api/embedded/altcha-challenge` returns 404) and sends are accepted without a
  solution.
- `monitor`: challenges are handed out and solutions verified, but a send that
  lacks or fails one is still accepted and logged (`event=altcha_monitor_miss`).
  Use this to watch the missing-solution rate fall as updated apps roll out.
- `enforced`: a send is rejected unless it carries a valid, unused solution.

`secret` signs the challenges and must be set (and kept secret) for `monitor`
and `enforced`. The algorithm is pinned to `PBKDF2/SHA-256` so the Go and Dart
bindings interoperate; `cost` (PBKDF2 iterations per attempt) and
`key_prefix_length` (leading derived-key bytes a solution must match) set the
work a client spends and can be raised without a client update. Single-use
tracking uses the configured `storage_type` (memory or Redis) so a solved
challenge cannot be replayed across instances; under enforcement a storage
error fails closed (the send is rejected).

### Embedded app attestation

App attestation proves that an embedded send comes from the real Yivi app on a
real device: Android hardware key attestation (no Google Play services needed)
or iOS App Attest. It is disabled by default. The check itself is the shared module
[go-app-attestation](https://github.com/privacybydesign/go-app-attestation).

```json
"attestation_backend": "monitor",
"attestation_config": {
    "secret": "<long random string>",
    "android_package_names": ["org.irmacard.cardemu"],
    "android_signing_cert_sha256": ["<hex SHA-256 of each signing certificate>"],
    "android_verified_boot_keys": ["<hex verified boot key of each other OS to accept>"],
    "ios_app_ids": ["<team id>.<bundle id>"],
    "unattested_limit_per_hour": 20
}
```

`attestation_backend` selects the rollout state:

- `disabled` (or omitted): `GET /api/embedded/attestation-challenge` returns 404
  and nothing is checked.
- `monitor`: attestations are verified and logged (`event=attestation_ok`,
  `event=attestation_miss` with the platform and the reason), nothing is refused.
  A malformed attestation counts as a missing one, here and under `enforced`.
- `enforced`: sends without a valid attestation (old apps, devices that cannot
  attest, forged or reused proofs) together get `unattested_limit_per_hour` SMS
  per hour; above that they get `error:ratelimit`. Attested sends are unaffected.

What the app does:

1. `GET /api/embedded/attestation-challenge` returns `{"challenge": "..."}`,
   valid for five minutes and usable once. A 404 means: send without attestation.
2. Compute `SHA-256(challenge + phone)` over the UTF-8 strings, with `phone`
   exactly as sent in the request.
3. Android: generate a fresh Keystore key with that hash as
   `setAttestationChallenge` and send `KeyStore.getCertificateChain()`. iOS:
   generate a fresh App Attest key and call `attestKey` with that hash as
   `clientDataHash`.
4. Add to the send request (byte values are standard base64):

```json
"attestation": {
    "challenge": "<challenge>",
    "android_cert_chain": ["<DER certificate, leaf first>", "..."],
    "ios_attestation": "<attestation object>"
}
```

Only one of `android_cert_chain` and `ios_attestation` is set. On Android the
device must have a locked bootloader and a verified OS, and no certificate in
the chain may be on Google's revocation list, which the issuer fetches from
`android.googleapis.com` (Android attestations fail until the first fetch). On
iOS only the production App Attest environment is accepted, and only builds from
TestFlight or the App Store. An attestation that does not say how the app was
distributed is judged on the environment alone; `event=ios_attestation_category`
logs what it said, `-1` for nothing.

A verified OS is the device maker's own, or another OS whose verified boot key
is listed in `android_verified_boot_keys`: the device then reports a locked
bootloader with boot state "self-signed" and that key. Without an entry such
devices count as unattested. Each OS has one key per supported device, so add
the new key when it starts supporting a device:

- GrapheneOS: <https://grapheneos.org/attestation.json> (see its
  [attestation compatibility guide](https://grapheneos.org/articles/attestation-compatibility-guide)).
- CalyxOS: the "AVB Boot Fingerprint" column on
  <https://calyxos.org/install/verify/>. Only the full 64-character values can
  be listed; the short ones (Motorola, older Pixels) are not the whole key hash.

#### Testing with a debug build

With `allow_debug_attestation` a debug build of the Yivi app can pass the check
on staging. Leave it off in production: whoever holds a debug key can then pass
off their own build as the real app.

```json
"allow_debug_attestation": true,
"android_debug_signing_certs": {
    "alice": "<hex SHA-256 of Alice's debug certificate>"
}
```

1. For Android, get the SHA-256 of your own debug certificate and add it under
   your name to `android_debug_signing_certs` in the staging config. While
   `allow_debug_attestation` is off, these certificates are ignored:

   ```bash
   keytool -list -v -keystore ~/.android/debug.keystore -storepass android | grep SHA256:
   ```

2. Run the app on a real phone with a locked bootloader (an emulator never
   passes), from `yivi_app` in irmamobile: `flutter run --flavor alpha`. The
   package `org.irmacard.cardemu.alpha` must be in `android_package_names`.
3. Add a phone number through the staging scheme (`pbdf-staging`). The `pbdf`
   scheme sends the request to production.
4. Look for `event=attestation_ok` in the issuer's log. In `monitor` the SMS
   arrives either way; `event=attestation_miss` gives the reason.

On iOS there is no certificate to add: sign the debug build with an Apple ID that
is in our team, and list the alpha app id in `ios_app_ids`.
