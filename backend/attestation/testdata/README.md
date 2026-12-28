# Test vectors

- `android/*.pem`: real key attestation chains from
  [android/keyattestation](https://github.com/android/keyattestation/tree/main/testdata)
  (Apache-2.0). `pixel9-rkp` is `caiman/sdk36/TEE_EC_RKP`, `pixel-2026-root` is
  `frankel/sdk37/TEE_EC_2026`, `sony-factory` is `sony-xperia10-iii/sdk33/TEE_EC`,
  `pixel3-unlocked` is `blueline/sdk28/TEE_EC_NONE`,
  `device-locked-0x01` is `invalid/malformed_rot_device_locked` and `pixel1-software` is
  `marlin/sdk29/TEE_EC_NONE`.
- `apple-attestation.b64`: the sample attestation object from Apple's
  [Attestation Object Validation Guide](https://developer.apple.com/documentation/devicecheck/attestation-object-validation-guide).
