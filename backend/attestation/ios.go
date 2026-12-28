package attestation

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/fxamacker/cbor"
)

var oidAppAttestNonce = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}

// Production App Attest environment. Development keys ("appattestdevelop")
// are refused: debug builds must set the appattest-environment entitlement.
const appAttestAAGUID = "appattest\x00\x00\x00\x00\x00\x00\x00"

// verifyIOS follows Apple's steps for a new key, minus storing it: every SMS
// request attests a fresh key, so there are no later assertions to check.
// https://developer.apple.com/documentation/devicecheck/validating-apps-that-connect-to-your-server
func (v *DeviceVerifier) verifyIOS(attestation, clientDataHash []byte) error {
	var obj struct {
		Fmt     string `cbor:"fmt"`
		AttStmt struct {
			X5c [][]byte `cbor:"x5c"`
		} `cbor:"attStmt"`
		AuthData []byte `cbor:"authData"`
	}
	if err := cbor.Unmarshal(attestation, &obj); err != nil {
		return fmt.Errorf("attestation object: %w", err)
	}
	if obj.Fmt != "apple-appattest" {
		return fmt.Errorf("unexpected attestation format %q", obj.Fmt)
	}
	// Apple sends the credential certificate and one intermediate. Each extra
	// one costs a signature check, before any rate limit.
	if n := len(obj.AttStmt.X5c); n > 2 {
		return fmt.Errorf("x5c has %d certificates, want at most 2", n)
	}
	certs, err := parseChain(obj.AttStmt.X5c)
	if err != nil {
		return err
	}
	opts := x509.VerifyOptions{
		Roots:       v.appleRoots,
		CurrentTime: v.now(),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	// Apple's intermediates are signed by the root. Check that before their keys
	// are used: a huge RSA key from the request costs seconds of CPU.
	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		if _, err := cert.Verify(opts); err != nil {
			return fmt.Errorf("intermediate certificate: %w", err)
		}
		intermediates.AddCert(cert)
	}
	opts.Intermediates = intermediates
	if _, err := certs[0].Verify(opts); err != nil {
		return err
	}

	var ext struct {
		Nonce []byte `asn1:"explicit,tag:1"`
	}
	if _, err := asn1.Unmarshal(extension(certs[0], oidAppAttestNonce), &ext); err != nil {
		return fmt.Errorf("nonce extension: %w", err)
	}
	nonce := sha256.Sum256(slices.Concat(obj.AuthData, clientDataHash))
	if !bytes.Equal(ext.Nonce, nonce[:]) {
		return errors.New("attested nonce does not match this challenge and phone number")
	}

	// authData: rpIdHash 32 | flags 1 | counter 4 | aaguid 16 | credIdLen 2 | credId
	ad := obj.AuthData
	if len(ad) < 87 {
		return errors.New("authenticator data is too short")
	}
	if !slices.Contains(v.iosAppIDHashes, [32]byte(ad[:32])) {
		return errors.New("app id is not ours")
	}
	if binary.BigEndian.Uint32(ad[33:]) != 0 {
		return errors.New("key has been used before")
	}
	if string(ad[37:53]) != appAttestAAGUID {
		return errors.New("not a production App Attest key")
	}
	pub, ok := certs[0].PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("credential key is not ECDSA")
	}
	point, err := pub.Bytes()
	if err != nil {
		return err
	}
	keyID := sha256.Sum256(point)
	if binary.BigEndian.Uint16(ad[53:]) != 32 || !bytes.Equal(ad[55:87], keyID[:]) {
		return errors.New("credential id does not match the certificate key")
	}
	return nil
}
