// Package attestation checks that an embedded SMS request comes from the real
// Yivi app on a real device: Android hardware key attestation or iOS App
// Attest. The README ("Embedded app attestation") describes what the app sends.
//
// The app fetches a one-time challenge, has the platform attest a fresh key
// over SHA-256(challenge + phone number), and sends the result along with the
// SMS request. Both platforms are verified offline against embedded roots.
package attestation

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Captured from https://android.googleapis.com/attestation/root.
// shortcut: roots are embedded, refresh this file when Google adds a root.
// The ML-DSA root is listed but Go cannot verify its chains yet.
//
//go:embed roots/google.pem
var googleRootsPEM []byte

// https://www.apple.com/certificateauthority/Apple_App_Attestation_Root_CA.pem
//
//go:embed roots/apple.pem
var appleRootPEM []byte

const challengeTTL = 5 * time.Minute

type Config struct {
	// Secret signs the challenges; required.
	Secret string `json:"secret"`
	// AndroidPackageNames and AndroidSigningCertSha256 (hex) identify our
	// Android builds. List every signing certificate in use (Play, F-Droid).
	AndroidPackageNames      []string `json:"android_package_names"`
	AndroidSigningCertSha256 []string `json:"android_signing_cert_sha256"`
	// AndroidVerifiedBootKeys (hex SHA-256) are the verified boot keys of
	// other operating systems we accept on a locked bootloader, such as
	// GrapheneOS. The device maker's own OS needs no entry.
	AndroidVerifiedBootKeys []string `json:"android_verified_boot_keys"`
	// IOSAppIDs are "<team id>.<bundle id>".
	IOSAppIDs []string `json:"ios_app_ids"`
	// UnattestedLimitPerHour is the number of SMS per hour that all requests
	// without a valid attestation share once attestation is enforced.
	UnattestedLimitPerHour int `json:"unattested_limit_per_hour"`
}

// Attestation is the "attestation" field of the embedded send request. Byte
// fields are standard base64 in JSON. Exactly one platform field is set.
type Attestation struct {
	// Challenge as handed out by the challenge endpoint.
	Challenge string `json:"challenge"`
	// AndroidCertChain is KeyStore.getCertificateChain() of the attested key
	// (DER, leaf first).
	AndroidCertChain [][]byte `json:"android_cert_chain,omitempty"`
	// IOSAttestation is the object returned by DCAppAttestService.attestKey.
	IOSAttestation []byte `json:"ios_attestation,omitempty"`
}

// SeenStore makes challenges single-use; altcha's stores satisfy it.
type SeenStore interface {
	MarkSeen(key string, ttl time.Duration) (bool, error)
}

type Verifier interface {
	NewChallenge() string
	// Verify returns nil when a is a valid, unused attestation for phone.
	// platform is "android", "ios" or "none" and is meant for logging.
	Verify(a *Attestation, phone string) (platform string, err error)
}

var (
	ErrMissing      = errors.New("no attestation")
	ErrBadChallenge = errors.New("challenge is not ours")
	ErrExpired      = errors.New("challenge has expired")
	ErrReplayed     = errors.New("challenge has already been used")
)

type DeviceVerifier struct {
	secret          []byte
	seen            SeenStore
	androidRoots    []*x509.Certificate
	appleRoots      *x509.CertPool
	androidPackages []string
	androidDigests  []string // raw SHA-256 bytes, as string for comparison
	androidBootKeys []string // same
	iosAppIDHashes  [][32]byte
	revoked         revocations
	now             func() time.Time
}

// New builds a verifier and starts refreshing the Android revocation list in
// the background. Android attestations are rejected until its first fetch.
func New(cfg Config, seen SeenStore) (*DeviceVerifier, error) {
	v, err := newVerifier(cfg, seen)
	if err != nil {
		return nil, err
	}
	go v.revoked.keepFresh()
	return v, nil
}

func newVerifier(cfg Config, seen SeenStore) (*DeviceVerifier, error) {
	if cfg.Secret == "" {
		return nil, errors.New("attestation secret must not be empty")
	}
	v := &DeviceVerifier{
		secret:          []byte(cfg.Secret),
		seen:            seen,
		appleRoots:      x509.NewCertPool(),
		androidPackages: cfg.AndroidPackageNames,
		now:             time.Now,
	}
	for block, rest := pem.Decode(googleRootsPEM); block != nil; block, rest = pem.Decode(rest) {
		root, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("embedded google root: %w", err)
		}
		v.androidRoots = append(v.androidRoots, root)
	}
	if len(v.androidRoots) == 0 || !v.appleRoots.AppendCertsFromPEM(appleRootPEM) {
		return nil, errors.New("failed to load embedded attestation roots")
	}
	var err error
	if v.androidDigests, err = sha256List("android_signing_cert_sha256", cfg.AndroidSigningCertSha256); err != nil {
		return nil, err
	}
	if v.androidBootKeys, err = sha256List("android_verified_boot_keys", cfg.AndroidVerifiedBootKeys); err != nil {
		return nil, err
	}
	for _, appID := range cfg.IOSAppIDs {
		v.iosAppIDHashes = append(v.iosAppIDHashes, sha256.Sum256([]byte(appID)))
	}
	return v, nil
}

// sha256List decodes hex SHA-256 values from the config, with or without
// keytool's colons, into raw bytes kept as strings for comparison.
func sha256List(field string, values []string) ([]string, error) {
	var out []string
	for _, value := range values {
		raw, err := hex.DecodeString(strings.ReplaceAll(value, ":", ""))
		if err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("%s %q is not a hex SHA-256 digest", field, value)
		}
		out = append(out, string(raw))
	}
	return out, nil
}

// NewChallenge returns expiry (8 bytes) + random (16) + HMAC over both,
// base64url encoded, so it can be checked without storing it.
func (v *DeviceVerifier) NewChallenge() string {
	b := make([]byte, 24)
	binary.BigEndian.PutUint64(b, uint64(v.now().Add(challengeTTL).Unix()))
	_, _ = rand.Read(b[8:]) // never fails
	return base64.RawURLEncoding.EncodeToString(append(b, v.mac(b)...))
}

func (v *DeviceVerifier) mac(b []byte) []byte {
	h := hmac.New(sha256.New, v.secret)
	h.Write(b)
	return h.Sum(nil)
}

func (v *DeviceVerifier) Verify(a *Attestation, phone string) (string, error) {
	if a == nil {
		return "none", ErrMissing
	}
	platform := "none"
	switch {
	case len(a.AndroidCertChain) > 0:
		platform = "android"
	case len(a.IOSAttestation) > 0:
		platform = "ios"
	default:
		return platform, ErrMissing
	}

	raw, err := base64.RawURLEncoding.DecodeString(a.Challenge)
	if err != nil || len(raw) != 24+sha256.Size || !hmac.Equal(raw[24:], v.mac(raw[:24])) {
		return platform, ErrBadChallenge
	}
	remaining := time.Unix(int64(binary.BigEndian.Uint64(raw)), 0).Sub(v.now())
	if remaining <= 0 {
		return platform, ErrExpired
	}

	// What the device attests to: ties the proof to this challenge and number.
	bound := sha256.Sum256([]byte(a.Challenge + phone))
	if platform == "android" {
		err = v.verifyAndroid(a.AndroidCertChain, bound[:])
	} else {
		err = v.verifyIOS(a.IOSAttestation, bound[:])
	}
	if err != nil {
		return platform, err
	}

	// Only a valid attestation spends its challenge, so junk cannot burn one.
	// Keyed on the decoded bytes: base64 has several spellings for the same value.
	fresh, err := v.seen.MarkSeen("attestation:"+hex.EncodeToString(raw[:24]), remaining)
	if err != nil {
		return platform, fmt.Errorf("failed to record challenge use: %w", err)
	}
	if !fresh {
		return platform, ErrReplayed
	}
	return platform, nil
}

// parseChain parses a non-empty DER certificate chain.
func parseChain(chain [][]byte) ([]*x509.Certificate, error) {
	if len(chain) == 0 {
		return nil, errors.New("empty certificate chain")
	}
	certs := make([]*x509.Certificate, len(chain))
	for i, der := range chain {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("certificate %d: %w", i, err)
		}
		certs[i] = cert
	}
	return certs, nil
}

func extension(cert *x509.Certificate, oid asn1.ObjectIdentifier) []byte {
	for _, e := range cert.Extensions {
		if e.Id.Equal(oid) {
			return e.Value
		}
	}
	return nil
}
