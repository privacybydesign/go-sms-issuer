package attestation

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go-sms-issuer/altcha"

	"github.com/fxamacker/cbor"
	"github.com/stretchr/testify/require"
)

const (
	testPackage = "org.irmacard.cardemu"
	testDigest  = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	testPhone   = "+31612345678"
	// signing certificate of Google's test app in the real chains
	googleDigest = "103938ee4537e59e8ee792f654504fb8346fc6b346d0bbc4415fc339fcfc8ec1"
)

func date(s string) time.Time {
	d, _ := time.Parse(time.DateOnly, s)
	return d
}

func newTestVerifier(t *testing.T, cfg Config, now time.Time) *DeviceVerifier {
	t.Helper()
	cfg.Secret = "test-secret"
	v, err := newVerifier(cfg, altcha.NewInMemorySeenStore())
	require.NoError(t, err)
	v.revoked.serials = map[string]struct{}{}
	v.now = func() time.Time { return now }
	return v
}

func loadChain(t *testing.T, name string) [][]byte {
	t.Helper()
	rest, err := os.ReadFile("testdata/android/" + name + ".pem")
	require.NoError(t, err)
	var chain [][]byte
	for block, rest := pem.Decode(rest); block != nil; block, rest = pem.Decode(rest) {
		chain = append(chain, block.Bytes)
	}
	return chain
}

// Real chains from real devices: this is what guards against Go's ASN.1 and
// X.509 parsers disagreeing with what phones actually produce.
func TestAndroidRealChains(t *testing.T) {
	sonyChallenge, _ := base64.StdEncoding.DecodeString("Pq/k1d0AkN5aQrQytCSBr1zimWNlayWExZpJLeFtAMk=")
	lockedChallenge, _ := base64.StdEncoding.DecodeString("AZsRWhf98ms3EwlGcIDQrsG1oMHGp6M1C5IFYGWfp5uXohp1Gpv58DEyO5klNhncxMMaSoq6AzUAYyFiDyxws+gPDFBPZHS19IeJj+WHfPLZ18LNJV4jX6c=")
	pixel9 := Config{AndroidPackageNames: []string{"com.google.android.attestation"}, AndroidSigningCertSha256: []string{googleDigest}}
	pixel9Challenge := "d688d763-6118-4ca6-94b2-e6cd9ed7e4e4"
	collector := Config{AndroidPackageNames: []string{"com.google.wireless.android.security.attestationverifier.collector"}, AndroidSigningCertSha256: []string{googleDigest}}

	tests := []struct {
		name, chain, challenge string
		cfg                    Config
		now                    string
		wantErr                string // empty means the attestation is accepted
	}{
		{"remotely provisioned key", "pixel9-rkp", pixel9Challenge, pixel9, "2025-09-26", ""},
		{"2026 ECDSA root", "pixel-2026-root", "146aaf16-7814-4e44-acdb-e5d652a7b602", pixel9, "2026-11-08", ""},
		// attestation key is not a CA and the chain expired in May 2026
		{"expired factory chain", "sony-factory", string(sonyChallenge), Config{
			AndroidPackageNames:      []string{"com.android.vending"},
			AndroidSigningCertSha256: []string{"F0:FD:6C:5B:41:0F:25:CB:25:C3:B5:33:46:C8:97:2F:AE:30:F8:EE:74:11:DF:91:04:80:AD:6B:2D:60:DB:83"},
		}, "2026-12-21", ""},
		{"locked encoded as 0x01", "device-locked-0x01", string(lockedChallenge), Config{
			AndroidPackageNames:      []string{"com.google.android.apps.photos"},
			AndroidSigningCertSha256: []string{"3d7a1223019aa39d9ea0e3436ab7c0896bfb4fb679f4de5fe7c23f326c8f994a"},
		}, "2026-12-21", ""},
		{"expired remotely provisioned chain", "pixel9-rkp", pixel9Challenge, pixel9, "2026-12-21", "not valid now"},
		{"other challenge", "pixel9-rkp", "something else", pixel9, "2025-09-26", "does not match"},
		{"other package", "pixel9-rkp", pixel9Challenge, Config{AndroidPackageNames: []string{testPackage}, AndroidSigningCertSha256: []string{googleDigest}}, "2025-09-26", "is not ours"},
		{"other signing certificate", "pixel9-rkp", pixel9Challenge, Config{AndroidPackageNames: pixel9.AndroidPackageNames, AndroidSigningCertSha256: []string{testDigest}}, "2025-09-26", "not signed with one of our certificates"},
		{"unlocked bootloader", "pixel3-unlocked", "challenge", collector, "2026-12-21", "bootloader is unlocked"},
		{"software attestation", "pixel1-software", "challenge", collector, "2026-12-21", "unknown kind"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := newTestVerifier(t, tt.cfg, date(tt.now)).verifyAndroid(loadChain(t, tt.chain), []byte(tt.challenge))
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestAndroidRevocation(t *testing.T) {
	cfg := Config{AndroidPackageNames: []string{"com.google.android.attestation"}, AndroidSigningCertSha256: []string{googleDigest}}
	chain := loadChain(t, "pixel9-rkp")
	challenge := []byte("d688d763-6118-4ca6-94b2-e6cd9ed7e4e4")
	intermediate, err := x509.ParseCertificate(chain[2])
	require.NoError(t, err)

	// the list as Google serves it, with a hex and a decimal entry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/empty":
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{"entries": {"` + intermediate.SerialNumber.Text(16) + `": {"status": "REVOKED", "reason": "KEY_COMPROMISE"}, "6681152659205225093": {"status": "REVOKED"}}}`))
		}
	}))
	defer server.Close()

	v := newTestVerifier(t, cfg, date("2025-09-26"))
	v.revoked.serials = nil
	require.ErrorContains(t, v.verifyAndroid(chain, challenge), "not loaded yet")
	require.NoError(t, v.revoked.fetch(server.URL))
	require.ErrorContains(t, v.verifyAndroid(chain, challenge), "is revoked")

	// a failed refresh keeps the list we have
	require.Error(t, v.revoked.fetch(server.URL+"/down"))
	require.Error(t, v.revoked.fetch(server.URL+"/empty"))
	require.ErrorContains(t, v.verifyAndroid(chain, challenge), "is revoked")

	decimal, _ := new(big.Int).SetString("6681152659205225093", 10)
	require.ErrorContains(t, v.revoked.check([]*x509.Certificate{{SerialNumber: decimal}}), "is revoked")
}

// fakeDevice is a factory-provisioned phone under a test root, so tests can
// attest whatever they need.
type fakeDevice struct {
	t        *testing.T
	upper    [][]byte // attestation key, intermediate and root certificates
	batch    *x509.Certificate
	batchKey *ecdsa.PrivateKey
}

func issue(t *testing.T, tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	tmpl.SerialNumber, _ = rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl.NotAfter = date("2100-01-01")
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func newFakeDevice(t *testing.T, v *DeviceVerifier) *fakeDevice {
	root, rootKey := issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "test root"}}, nil, nil)
	v.androidRoots = []*x509.Certificate{root}
	intermediate, intermediateKey := issue(t, &x509.Certificate{Subject: pkix.Name{SerialNumber: "0123"}}, root, rootKey)
	batch, batchKey := issue(t, &x509.Certificate{Subject: pkix.Name{SerialNumber: "4567"}}, intermediate, intermediateKey)
	return &fakeDevice{t, [][]byte{batch.Raw, intermediate.Raw, root.Raw}, batch, batchKey}
}

type attested struct {
	challenge []byte
	level     asn1.Enumerated
	locked    bool
	pkg       string
	bootState asn1.Enumerated
	bootKey   []byte
}

func (a attested) extension(t *testing.T) pkix.Extension {
	locked := asn1.RawValue{Tag: asn1.TagBoolean, Bytes: []byte{0}}
	if a.locked {
		locked.Bytes = []byte{0xff}
	}
	rot, err := asn1.Marshal(rootOfTrust{VerifiedBootKey: a.bootKey, DeviceLocked: locked, VerifiedBootState: a.bootState})
	require.NoError(t, err)
	digest, _ := new(big.Int).SetString(testDigest, 16)
	app, err := asn1.Marshal(applicationID{
		Packages:         []packageInfo{{Name: []byte(a.pkg), Version: 1}},
		SignatureDigests: [][]byte{digest.FillBytes(make([]byte, 32))},
	})
	require.NoError(t, err)
	appOctets, err := asn1.Marshal(app)
	require.NoError(t, err)
	der, err := asn1.Marshal(keyDescription{
		AttestationSecurityLevel: a.level,
		KeyMintSecurityLevel:     a.level,
		AttestationChallenge:     a.challenge,
		SoftwareEnforced:         []asn1.RawValue{{Class: asn1.ClassContextSpecific, Tag: tagApplicationID, IsCompound: true, Bytes: appOctets}},
		HardwareEnforced:         []asn1.RawValue{{Class: asn1.ClassContextSpecific, Tag: tagRootOfTrust, IsCompound: true, Bytes: rot}},
	})
	require.NoError(t, err)
	return pkix.Extension{Id: oidKeyDescription, Value: der}
}

// attest returns the chain for a fresh key as the device's keystore makes it,
// plus that key and its certificate.
func (d *fakeDevice) attest(a attested) ([][]byte, *x509.Certificate, *ecdsa.PrivateKey) {
	leaf, key := issue(d.t, &x509.Certificate{
		Subject:         pkix.Name{CommonName: "Android Keystore Key"},
		ExtraExtensions: []pkix.Extension{a.extension(d.t)},
	}, d.batch, d.batchKey)
	return append([][]byte{leaf.Raw}, d.upper...), leaf, key
}

func ourConfig() Config {
	return Config{AndroidPackageNames: []string{testPackage}, AndroidSigningCertSha256: []string{testDigest}}
}

func TestAndroidKeyDescriptionChecks(t *testing.T) {
	v := newTestVerifier(t, ourConfig(), time.Now())
	device := newFakeDevice(t, v)
	good := attested{challenge: []byte("c"), level: 1, locked: true, pkg: testPackage}

	chain, _, _ := device.attest(good)
	require.NoError(t, v.verifyAndroid(chain, []byte("c")))

	software := good
	software.level = 0
	chain, _, _ = device.attest(software)
	require.ErrorContains(t, v.verifyAndroid(chain, []byte("c")), "not hardware-backed")

	unlocked := good
	unlocked.locked = false
	chain, _, _ = device.attest(unlocked)
	require.ErrorContains(t, v.verifyAndroid(chain, []byte("c")), "bootloader is unlocked")
}

// An alternative OS such as GrapheneOS boots from a locked bootloader with its
// own key, which the device reports as "self-signed" next to that key.
func TestAndroidAcceptsListedVerifiedBootKeys(t *testing.T) {
	bootKey := bytes.Repeat([]byte{0xab}, 32)
	cfg := ourConfig()
	cfg.AndroidVerifiedBootKeys = []string{hex.EncodeToString(bootKey)}
	v := newTestVerifier(t, cfg, time.Now())
	device := newFakeDevice(t, v)
	listed := attested{challenge: []byte("c"), level: 1, locked: true, pkg: testPackage, bootState: 1, bootKey: bootKey}

	chain, _, _ := device.attest(listed)
	require.NoError(t, v.verifyAndroid(chain, []byte("c")))

	for name, change := range map[string]func(*attested){
		"another key":         func(a *attested) { a.bootKey = bytes.Repeat([]byte{0xcd}, 32) },
		"unlocked bootloader": func(a *attested) { a.locked = false },
		"unverified OS":       func(a *attested) { a.bootState = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			a := listed
			change(&a)
			chain, _, _ := device.attest(a)
			require.ErrorContains(t, v.verifyAndroid(chain, []byte("c")), "OS is not verified")
		})
	}
}

// The classic bypass: attest a key on a device you control (rooted, or just
// another app), then use that key to sign a certificate that claims whatever
// you like.
func TestAndroidRejectsForgedCertificateBelowAttestedKey(t *testing.T) {
	v := newTestVerifier(t, ourConfig(), time.Now())
	device := newFakeDevice(t, v)

	honestChain, attestedCert, attestedKey := device.attest(attested{challenge: []byte("x"), level: 1, locked: false, pkg: "evil.app"})
	forged, _ := issue(t, &x509.Certificate{
		Subject:         pkix.Name{CommonName: "Android Keystore Key"},
		ExtraExtensions: []pkix.Extension{attested{challenge: []byte("c"), level: 1, locked: true, pkg: testPackage}.extension(t)},
	}, attestedCert, attestedKey)

	err := v.verifyAndroid(append([][]byte{forged.Raw}, honestChain...), []byte("c"))
	require.ErrorContains(t, err, "want 3")
}

func TestAndroidRejectsMalformedChains(t *testing.T) {
	v := newTestVerifier(t, ourConfig(), time.Now())
	// leaf, attestation key, intermediate, root
	chain, _, _ := newFakeDevice(t, v).attest(attested{challenge: []byte("c"), level: 1, locked: true, pkg: testPackage})
	require.NoError(t, v.verifyAndroid(chain, []byte("c")))

	otherRoot := newTestVerifier(t, ourConfig(), time.Now())
	newFakeDevice(t, otherRoot)

	tests := []struct {
		name    string
		chain   [][]byte
		v       *DeviceVerifier
		wantErr string
	}{
		{"no certificates", nil, v, "empty"},
		{"not a certificate", [][]byte{[]byte("junk")}, v, "certificate 0"},
		{"only the root", chain[3:], v, "only a root"},
		{"attestation key left out", [][]byte{chain[0], chain[2], chain[3]}, v, "want 3"},
		{"wrong order", [][]byte{chain[1], chain[0], chain[2], chain[3]}, v, "not signed by"},
		{"root we do not trust", chain, otherRoot, "does not lead to a Google attestation root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorContains(t, tt.v.verifyAndroid(tt.chain, []byte("c")), tt.wantErr)
		})
	}
}

// fakeAppAttest builds an attestation object the way App Attest does, under a
// test root, so tests can change what a real one never lets you change. edit
// gets the authenticator data before it is signed for.
func fakeAppAttest(t *testing.T, v *DeviceVerifier, appID string, clientDataHash []byte, edit func(authData []byte)) []byte {
	t.Helper()
	root, rootKey := issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "test root"}, IsCA: true, BasicConstraintsValid: true}, nil, nil)
	v.appleRoots = x509.NewCertPool()
	v.appleRoots.AddCert(root)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	point, err := key.PublicKey.Bytes()
	require.NoError(t, err)
	keyID := sha256.Sum256(point)
	appHash := sha256.Sum256([]byte(appID))

	// rpIdHash | flags | counter | aaguid | credIdLen | credId
	authData := slices.Concat(appHash[:], []byte{0x40}, make([]byte, 4), []byte(appAttestAAGUID), []byte{0, 32}, keyID[:])
	edit(authData)

	nonce := sha256.Sum256(slices.Concat(authData, clientDataHash))
	extension, err := asn1.Marshal(struct {
		Nonce []byte `asn1:"explicit,tag:1"`
	}{nonce[:]})
	require.NoError(t, err)
	credCert, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:    big.NewInt(1),
		NotAfter:        date("2100-01-01"),
		ExtraExtensions: []pkix.Extension{{Id: oidAppAttestNonce, Value: extension}},
	}, root, &key.PublicKey, rootKey)
	require.NoError(t, err)

	object, err := cbor.Marshal(map[string]any{
		"fmt":      "apple-appattest",
		"attStmt":  map[string]any{"x5c": [][]byte{credCert}},
		"authData": authData,
	}, cbor.EncOptions{})
	require.NoError(t, err)
	return object
}

func TestIOSAuthenticatorDataChecks(t *testing.T) {
	const appID = "TEAMID1234.app.example"
	hash := []byte("client data hash")
	tests := []struct {
		name    string
		edit    func(authData []byte)
		wantErr string // empty means the attestation is accepted
	}{
		{"untouched", func([]byte) {}, ""},
		{"development environment", func(ad []byte) { copy(ad[37:], "appattestdevelop") }, "not a production App Attest key"},
		{"key used before", func(ad []byte) { ad[36] = 1 }, "used before"},
		{"another key", func(ad []byte) { ad[60] ^= 1 }, "credential id"},
		{"another app", func(ad []byte) { ad[0] ^= 1 }, "app id is not ours"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newTestVerifier(t, Config{IOSAppIDs: []string{appID}}, time.Now())
			err := v.verifyIOS(fakeAppAttest(t, v, appID, hash, tt.edit), hash)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}

	// and through the front door, bound to a challenge and phone number
	v := newTestVerifier(t, Config{IOSAppIDs: []string{appID}}, time.Now())
	challenge := v.NewChallenge()
	bound := sha256.Sum256([]byte(challenge + testPhone))
	platform, err := v.Verify(&Attestation{Challenge: challenge, IOSAttestation: fakeAppAttest(t, v, appID, bound[:], func([]byte) {})}, testPhone)
	require.NoError(t, err)
	require.Equal(t, "ios", platform)
}

func TestIOSAppleSample(t *testing.T) {
	encoded, err := os.ReadFile("testdata/apple-attestation.b64")
	require.NoError(t, err)
	attestation, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	require.NoError(t, err)

	// values from Apple's guide; the sample certificate was valid for three days
	cfg := Config{IOSAppIDs: []string{"1234567890.com.example.myapp"}}
	clientData := []byte("example_server_challenge")
	valid := date("2026-04-21")

	require.NoError(t, newTestVerifier(t, cfg, valid).verifyIOS(attestation, clientData))
	require.ErrorContains(t, newTestVerifier(t, cfg, valid).verifyIOS(attestation, []byte("other")), "does not match")
	require.ErrorContains(t, newTestVerifier(t, Config{IOSAppIDs: []string{"1234567890.com.example.other"}}, valid).verifyIOS(attestation, clientData), "app id is not ours")
	require.ErrorContains(t, newTestVerifier(t, cfg, date("2026-12-21")).verifyIOS(attestation, clientData), "expired")

	tampered := []byte(string(attestation))
	tampered[len(tampered)-40] ^= 1
	require.Error(t, newTestVerifier(t, cfg, valid).verifyIOS(tampered, clientData))
}

func TestVerifyBindsChallengeAndPhone(t *testing.T) {
	now := time.Now()
	v := newTestVerifier(t, ourConfig(), now)
	device := newFakeDevice(t, v)
	request := func(challenge, phone string) *Attestation {
		bound := sha256.Sum256([]byte(challenge + phone))
		chain, _, _ := device.attest(attested{challenge: bound[:], level: 2, locked: true, pkg: testPackage})
		return &Attestation{Challenge: challenge, AndroidCertChain: chain}
	}

	_, err := v.Verify(nil, testPhone)
	require.ErrorIs(t, err, ErrMissing)
	_, err = v.Verify(&Attestation{Challenge: v.NewChallenge()}, testPhone)
	require.ErrorIs(t, err, ErrMissing)

	a := request(v.NewChallenge(), testPhone)
	_, err = v.Verify(a, "+31687654321")
	require.ErrorContains(t, err, "does not match", "attestation is bound to the phone number")

	platform, err := v.Verify(a, testPhone)
	require.NoError(t, err)
	require.Equal(t, "android", platform)
	_, err = v.Verify(a, testPhone)
	require.ErrorIs(t, err, ErrReplayed)

	_, err = v.Verify(request("made-up", testPhone), testPhone)
	require.ErrorIs(t, err, ErrBadChallenge)
	other := newTestVerifier(t, Config{}, now)
	other.secret = []byte("other secret")
	_, err = v.Verify(request(other.NewChallenge(), testPhone), testPhone)
	require.ErrorIs(t, err, ErrBadChallenge)

	old := request(v.NewChallenge(), testPhone)
	v.now = func() time.Time { return now.Add(challengeTTL + time.Second) }
	_, err = v.Verify(old, testPhone)
	require.ErrorIs(t, err, ErrExpired)
}

func TestNewVerifierValidatesConfig(t *testing.T) {
	_, err := newVerifier(Config{}, nil)
	require.ErrorContains(t, err, "secret")
	_, err = newVerifier(Config{Secret: "s", AndroidSigningCertSha256: []string{"not hex"}}, nil)
	require.ErrorContains(t, err, "android_signing_cert_sha256")
	_, err = newVerifier(Config{Secret: "s", AndroidVerifiedBootKeys: []string{"abcd"}}, nil)
	require.ErrorContains(t, err, "android_verified_boot_keys")
}

// hugeKeyPair returns a certificate with a 400,000-bit RSA key and a leaf that
// claims to be signed by it. Checking that signature costs seconds of CPU.
func hugeKeyPair(t *testing.T) (leaf, parent []byte) {
	t.Helper()
	modulus := make([]byte, 50000)
	_, _ = rand.Read(modulus)
	modulus[0] |= 0x80
	modulus[len(modulus)-1] |= 1
	name := pkix.Name{CommonName: "huge"}

	signer, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	parentTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: name, NotAfter: date("2100-01-01"), IsCA: true, BasicConstraintsValid: true}
	parent, err = x509.CreateCertificate(rand.Reader, parentTmpl, &x509.Certificate{Subject: pkix.Name{CommonName: "top"}}, &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: 1<<31 - 1}, signer)
	require.NoError(t, err)

	leaf, err = x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: date("2100-01-01")}, &x509.Certificate{Subject: name}, &signer.PublicKey, signer)
	require.NoError(t, err)
	var outer struct {
		TBS, Alg  asn1.RawValue
		Signature asn1.BitString
	}
	_, err = asn1.Unmarshal(leaf, &outer)
	require.NoError(t, err)
	modulus[0] = 0 // below the modulus, or it is refused right away
	outer.Signature = asn1.BitString{Bytes: modulus, BitLength: 8 * len(modulus)}
	leaf, err = asn1.Marshal(outer)
	require.NoError(t, err)
	return leaf, parent
}

func TestAndroidChecksNoSignatureWithUnverifiedKey(t *testing.T) {
	leaf, parent := hugeKeyPair(t)
	top, _ := issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "top", SerialNumber: "1"}}, nil, nil)
	other, _ := issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "other"}}, nil, nil)
	v := newTestVerifier(t, ourConfig(), date("2026-12-21"))
	err := v.verifyAndroid([][]byte{leaf, parent, top.Raw, other.Raw}, nil)
	// the top certificate is refused before the huge key is ever used
	require.ErrorContains(t, err, "does not lead to a Google attestation root")
}

func TestIOSChecksNoSignatureWithUnverifiedKey(t *testing.T) {
	leaf, parent := hugeKeyPair(t)
	object, err := cbor.Marshal(map[string]any{
		"fmt": "apple-appattest", "attStmt": map[string]any{"x5c": [][]byte{leaf, parent}}, "authData": []byte{},
	}, cbor.EncOptions{})
	require.NoError(t, err)
	v := newTestVerifier(t, ourConfig(), date("2026-12-21"))
	err = v.verifyIOS(object, nil)
	require.ErrorContains(t, err, "intermediate")
}

func TestIOSLimitsCertificateCount(t *testing.T) {
	encoded, err := os.ReadFile("testdata/apple-attestation.b64")
	require.NoError(t, err)
	attestation, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	require.NoError(t, err)
	var sample struct {
		AttStmt struct {
			X5c [][]byte `cbor:"x5c"`
		} `cbor:"attStmt"`
	}
	require.NoError(t, cbor.Unmarshal(attestation, &sample))
	chain := sample.AttStmt.X5c
	require.Len(t, chain, 2)
	chain = append(chain, slices.Repeat(chain[1:], 150)...)
	object, err := cbor.Marshal(map[string]any{
		"fmt": "apple-appattest", "attStmt": map[string]any{"x5c": chain}, "authData": []byte{},
	}, cbor.EncOptions{})
	require.NoError(t, err)
	v := newTestVerifier(t, ourConfig(), date("2026-04-21"))
	require.ErrorContains(t, v.verifyIOS(object, nil), "want at most 2")
}
