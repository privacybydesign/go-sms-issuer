package attestation

import (
	"bytes"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Schema: https://source.android.com/docs/security/features/keystore/attestation#schema
var oidKeyDescription = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}

const (
	tagRootOfTrust   = 704
	tagApplicationID = 709
)

type keyDescription struct {
	AttestationVersion       int
	AttestationSecurityLevel asn1.Enumerated // 0 software, 1 TEE, 2 StrongBox
	KeyMintVersion           int
	KeyMintSecurityLevel     asn1.Enumerated
	AttestationChallenge     []byte
	UniqueID                 []byte
	SoftwareEnforced         []asn1.RawValue
	HardwareEnforced         []asn1.RawValue
}

type rootOfTrust struct {
	VerifiedBootKey   []byte
	DeviceLocked      asn1.RawValue   // BOOLEAN; some phones encode true as 0x01, which Go refuses to read as a bool
	VerifiedBootState asn1.Enumerated // 0 verified, 1 self-signed
}

type applicationID struct {
	Packages         []packageInfo `asn1:"set"`
	SignatureDigests [][]byte      `asn1:"set"`
}

type packageInfo struct {
	Name    []byte
	Version int64
}

func (v *DeviceVerifier) verifyAndroid(chain [][]byte, challenge []byte) error {
	certs, err := parseChain(chain)
	if err != nil {
		return err
	}
	if err := v.verifyAndroidChain(certs); err != nil {
		return err
	}
	if err := v.revoked.check(certs); err != nil {
		return err
	}

	var kd keyDescription
	if _, err := asn1.Unmarshal(extension(certs[0], oidKeyDescription), &kd); err != nil {
		return fmt.Errorf("key description: %w", err)
	}
	if kd.AttestationSecurityLevel < 1 || kd.KeyMintSecurityLevel < 1 {
		return errors.New("key is not hardware-backed")
	}
	if !bytes.Equal(kd.AttestationChallenge, challenge) {
		return errors.New("attested challenge does not match this challenge and phone number")
	}

	// The OS, not the secure hardware, fills in the application id, so it only
	// means something on a locked device running a verified OS. The root of
	// trust itself must come from the hardware-enforced list.
	var rot rootOfTrust
	if err := authorization(kd.HardwareEnforced, tagRootOfTrust, &rot); err != nil {
		return fmt.Errorf("root of trust: %w", err)
	}
	// A locked bootloader only boots an OS signed with the key it reports:
	// the device maker's (verified), or one the owner installed (self-signed),
	// which we accept for the operating systems listed in the config.
	trustedOS := rot.VerifiedBootState == 0 ||
		rot.VerifiedBootState == 1 && slices.Contains(v.androidBootKeys, string(rot.VerifiedBootKey))
	locked := rot.DeviceLocked.Class == asn1.ClassUniversal && rot.DeviceLocked.Tag == asn1.TagBoolean &&
		len(rot.DeviceLocked.Bytes) == 1 && rot.DeviceLocked.Bytes[0] != 0
	if !locked || !trustedOS {
		return errors.New("bootloader is unlocked or the OS is not verified")
	}

	var rawApp []byte
	if err := authorization(kd.SoftwareEnforced, tagApplicationID, &rawApp); err != nil {
		return fmt.Errorf("application id: %w", err)
	}
	var app applicationID
	if _, err := asn1.Unmarshal(rawApp, &app); err != nil {
		return fmt.Errorf("application id: %w", err)
	}
	if len(app.Packages) == 0 {
		return errors.New("application id has no package")
	}
	for _, p := range app.Packages {
		if !slices.Contains(v.androidPackages, string(p.Name)) {
			return fmt.Errorf("package %q is not ours", p.Name)
		}
	}
	if !slices.ContainsFunc(app.SignatureDigests, func(d []byte) bool {
		return slices.Contains(v.androidDigests, string(d))
	}) {
		return errors.New("app is not signed with one of our certificates")
	}
	return nil
}

// verifyAndroidChain follows Google's reference validator
// (github.com/android/keyattestation) instead of x509.Verify. Older devices
// have attestation certificates that are not marked as CA, and factory
// certificates that have expired and cannot be replaced; RFC 5280 validation
// rejects both. In its place the chain must have exactly the expected shape,
// so the leaf is always signed by a key inside secure hardware and a genuine
// attested key cannot vouch for a forged certificate below it.
func (v *DeviceVerifier) verifyAndroidChain(certs []*x509.Certificate) error {
	// Android sends the root along; only our embedded roots count.
	if last := certs[len(certs)-1]; bytes.Equal(last.RawIssuer, last.RawSubject) {
		certs = certs[:len(certs)-1]
	}
	if len(certs) == 0 {
		return errors.New("certificate chain is only a root")
	}

	// The certificate signed by the root tells how the device got its
	// attestation key: at the factory (intermediate, attestation key, leaf) or
	// from Google's servers (one more intermediate).
	top := certs[len(certs)-1].Subject
	var factory bool
	want := 4
	switch {
	case top.SerialNumber != "":
		factory, want = true, 3
	case top.CommonName == "Droid CA2" && slices.Equal(top.Organization, []string{"Google LLC"}):
	default:
		return errors.New("unknown kind of attestation certificate chain")
	}
	if len(certs) != want {
		return fmt.Errorf("chain has %d certificates below the root, want %d", len(certs), want)
	}

	now := v.now()
	// From the root down, so no signature is checked with a key that is not
	// verified yet: a huge RSA key from the request costs seconds of CPU.
	for i := len(certs) - 1; i >= 0; i-- {
		cert := certs[i]
		if i == len(certs)-1 {
			if !slices.ContainsFunc(v.androidRoots, func(root *x509.Certificate) bool { return signedBy(cert, root) }) {
				return errors.New("chain does not lead to a Google attestation root")
			}
		} else if !signedBy(cert, certs[i+1]) {
			return fmt.Errorf("certificate %d is not signed by certificate %d", i, i+1)
		}
		if i == 0 {
			continue // the device sets the leaf's validity itself
		}
		if now.Before(cert.NotBefore) || (!factory && now.After(cert.NotAfter)) {
			return fmt.Errorf("certificate %d is not valid now", i)
		}
		if extension(cert, oidKeyDescription) != nil {
			return errors.New("key description on a non-leaf certificate")
		}
	}
	return nil
}

func signedBy(cert, parent *x509.Certificate) bool {
	return bytes.Equal(cert.RawIssuer, parent.RawSubject) &&
		parent.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// authorization unmarshals the EXPLICIT [tag] entry of an AuthorizationList.
func authorization(list []asn1.RawValue, tag int, out any) error {
	for _, e := range list {
		if e.Class == asn1.ClassContextSpecific && e.Tag == tag {
			_, err := asn1.Unmarshal(e.Bytes, out)
			return err
		}
	}
	return fmt.Errorf("tag %d is missing", tag)
}

const revocationListURL = "https://android.googleapis.com/attestation/status"

// revocations is Google's list of attestation certificates whose keys leaked
// or are flawed. A leaked key lets anyone forge attestations, so Android
// attestations fail closed while the list has never been fetched.
type revocations struct {
	mu      sync.RWMutex
	serials map[string]struct{} // nil until the first successful fetch
}

func (r *revocations) check(certs []*x509.Certificate) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.serials == nil {
		return errors.New("android revocation list is not loaded yet")
	}
	for _, cert := range certs {
		// Google lists serials in lowercase hex; older entries are decimal.
		for _, serial := range []string{cert.SerialNumber.Text(16), cert.SerialNumber.String()} {
			if _, revoked := r.serials[serial]; revoked {
				return fmt.Errorf("certificate %s is revoked", serial)
			}
		}
	}
	return nil
}

func (r *revocations) fetch(url string) error {
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	// Every entry is revoked or suspended, so only the keys matter.
	var list struct {
		Entries map[string]struct{} `json:"entries"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&list); err != nil {
		return err
	}
	if list.Entries == nil {
		return errors.New("response has no entries")
	}
	r.mu.Lock()
	r.serials = list.Entries
	r.mu.Unlock()
	return nil
}

func (r *revocations) keepFresh() {
	for {
		wait := time.Hour
		if err := r.fetch(revocationListURL); err != nil {
			slog.Error("failed to fetch android attestation revocation list", "error", err)
			wait = time.Minute
		}
		time.Sleep(wait)
	}
}
