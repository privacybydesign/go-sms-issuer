package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"go-sms-issuer/altcha"
	"go-sms-issuer/logging"
	rate "go-sms-issuer/rate_limiter"
	turnstile "go-sms-issuer/turnstile"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/mux"
	attestation "github.com/privacybydesign/go-app-attestation"
)

// maxRequestBodyBytes caps the number of bytes read from any request body.
// The JSON payloads we accept are tiny (a phone number, a language code and
// optionally a captcha token), so 4 KiB is a generous ceiling that still
// protects against a client streaming an unbounded body to exhaust memory.
const maxRequestBodyBytes = 4096

// maxEmbeddedSendBodyBytes is the larger cap for the embedded send: an app
// attestation (a base64 certificate chain or App Attest object) runs to
// roughly 10 KiB, and to some 50 KiB under Google's ML-DSA-87 root.
const maxEmbeddedSendBodyBytes = 128 * 1024

// e164Pattern matches an E.164 phone number: a leading '+', a non-zero first
// digit and up to 15 digits in total. https://en.wikipedia.org/wiki/E.164
var e164Pattern = regexp.MustCompile(`^\+[1-9]\d{1,14}$`)

// isValidE164 reports whether phone is a syntactically valid E.164 number.
func isValidE164(phone string) bool {
	return e164Pattern.MatchString(phone)
}

// blockedEmbeddedNetnumberPattern matches Dutch (+31) numbers whose netnumber
// (the first three digits after the country code) is in the range 970-978.
var blockedEmbeddedNetnumberPattern = regexp.MustCompile(`^\+3197[0-8]`)

// isAllowedEmbeddedPhone reports whether the embedded send policy permits
// sending an SMS to phone.
func isAllowedEmbeddedPhone(phone string) bool {
	return !blockedEmbeddedNetnumberPattern.MatchString(phone)
}

// allowedCountryPrefixes is the allowlist of E.164 country calling codes we
// send SMS to: the Netherlands (+31) and Belgium (+32). Every other
// destination is rejected on both send paths. Introduced to stop SMS pumping
// towards foreign number ranges.
var allowedCountryPrefixes = []string{"+31", "+32"}

// blockedSpamRangePattern matches the Dutch mobile range 06 35211 - 06 35247
// (E.164: +31635211 - +31635247), which was used for SMS pumping.
var blockedSpamRangePattern = regexp.MustCompile(`^\+316352(1[1-9]|[23]\d|4[0-7])`)

// isAllowedDestination reports whether the global send policy (applied to
// both the public and the embedded send path) permits sending an SMS to phone.
func isAllowedDestination(phone string) bool {
	if blockedSpamRangePattern.MatchString(phone) {
		return false
	}
	for _, prefix := range allowedCountryPrefixes {
		if strings.HasPrefix(phone, prefix) {
			return true
		}
	}
	return false
}

// same error message bodies as the old Java code
const ErrorPhoneNumberFormat = "error:phone-number-format"
const ErrorRateLimit = "error:ratelimit"
const ErrorCannotValidateToken = "error:cannot-validate-token"
const ErrorAddressMalformed = "error:address-malformed"
const ErrorInternal = "error:internal"
const ErrorBadRequest = "error:bad-request"
const ErrorSendingSms = "error:sending-sms"
const ErrorInvalidCaptcha = "error:invalid-captcha"
const ErrorPhoneNumberNotAllowed = "error:phone-number-not-allowed"

type ServerConfig struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	UseTls         bool   `json:"use_tls,omitempty"`
	TlsPrivKeyPath string `json:"tls_priv_key_path,omitempty"`
	TlsCertPath    string `json:"tls_cert_path,omitempty"`
}

type ServerState struct {
	irmaServerURL         string
	tokenStorage          TokenStorage
	smsSender             SmsSender
	jwtCreator            JwtCreator
	tokenGenerator        TokenGenerator
	smsTemplates          map[string]string
	sendSmsRateLimiter    *rate.TotalRateLimiter
	verifyCodeRateLimiter *rate.TotalRateLimiter
	turnstileVerifier     turnstile.TurnStileVerifier
	altchaVerifier        altcha.Verifier
	// attestationVerifier is nil when app attestation is disabled. While
	// attestationEnforced is false it only measures; once true, embedded sends
	// without a valid attestation share unattestedRateLimiter.
	attestationVerifier   attestation.Verifier
	attestationEnforced   bool
	unattestedRateLimiter rate.RateLimiter
	// trustedProxies lists the CIDR ranges of reverse proxies we trust to
	// set the X-Real-IP header. X-Real-IP is only honoured when the direct
	// peer (RemoteAddr) falls within one of these ranges; otherwise the
	// peer address is used.
	trustedProxies []*net.IPNet
}

type SpaHandler struct {
	staticPath string
	indexPath  string
}

type Server struct {
	server *http.Server
	config ServerConfig
}

func (s *Server) ListenAndServe() error {
	if s.config.UseTls {
		return s.server.ListenAndServeTLS(s.config.TlsCertPath, s.config.TlsPrivKeyPath)
	}

	return s.server.ListenAndServe()
}

func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

// ServeHTTP inspects the URL path to locate a file within the static dir
// on the SPA handler. If a file is found, it will be served. If not, the
// file located at the index path on the SPA handler will be served. This
// is suitable behavior for serving an SPA (single page application).
// https://github.com/gorilla/mux?tab=readme-ov-file#serving-single-page-applications
func (h SpaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Join internally call path.Clean to prevent directory traversal
	path := filepath.Join(h.staticPath, r.URL.Path)
	// check whether a file exists or is a directory at the given path
	fi, err := os.Stat(path)
	if os.IsNotExist(err) || fi.IsDir() {
		// file does not exist or path is a directory, serve index.html
		http.ServeFile(w, r, filepath.Join(h.staticPath, h.indexPath))
		return
	}

	if err != nil {
		// if we got an error (that wasn't that the file doesn't exist) stating the
		// file, return a 500 internal server error and stop
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// otherwise, use http.FileServer to serve the static file
	http.FileServer(http.Dir(h.staticPath)).ServeHTTP(w, r)
}

func NewServer(state *ServerState, config ServerConfig) (*Server, error) {
	router := mux.NewRouter()

	router.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		err := json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		if err != nil {
			slog.Error("failed to write health response", "error", err)
		}
	})

	// api to handle validating the phone number from within the Yivi app
	router.HandleFunc("/api/embedded/altcha-challenge", func(w http.ResponseWriter, r *http.Request) {
		handleEmbeddedAltchaChallenge(state, w, r)
	})
	router.HandleFunc("/api/embedded/attestation-challenge", func(w http.ResponseWriter, r *http.Request) {
		handleEmbeddedAttestationChallenge(state, w, r)
	})
	router.HandleFunc("/api/embedded/send", func(w http.ResponseWriter, r *http.Request) {
		handleEmbeddedIssuanceSendSms(state, w, r)
	})
	router.HandleFunc("/api/embedded/verify", func(w http.ResponseWriter, r *http.Request) {
		handleVerify(state, w, r)
	})

	// api to handle validating the phone number
	router.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		handleSendSms(state, w, r)
	})
	router.HandleFunc("/verify", func(w http.ResponseWriter, r *http.Request) {
		handleVerify(state, w, r)
	})
	spa := SpaHandler{staticPath: "../frontend/build", indexPath: "index.html"}
	router.PathPrefix("/").Handler(spa)

	addr := fmt.Sprintf("%v:%v", config.Host, config.Port)
	srv := &http.Server{
		Handler: router,
		Addr:    addr,
		// Good practice: enforce timeouts for servers you create!
		WriteTimeout: 15 * time.Second,
		ReadTimeout:  15 * time.Second,
	}

	return &Server{
		server: srv,
		config: config,
	}, nil
}

// -----------------------------------------------------------------------------------

type EmbeddedIssuance_SendSmsPayload struct {
	PhoneNumber string `json:"phone"`
	Language    string `json:"language"`
	// Altcha is the base64-encoded ALTCHA solution payload. It is only
	// consulted when the proof of work is in monitor or enforced mode.
	Altcha string `json:"altcha"`
	// Attestation proves the request comes from the real Yivi app on a real
	// device. Older apps do not send it. Kept raw, so that a malformed one
	// counts as no valid attestation instead of failing the whole request.
	Attestation json.RawMessage `json:"attestation,omitempty"`
}

// handleEmbeddedAltchaChallenge hands out an ALTCHA proof-of-work challenge for
// the embedded endpoint. When the proof of work is disabled it responds 404,
// which the client reads as "no challenge required" and falls back to sending
// directly.
func handleEmbeddedAltchaChallenge(state *ServerState, w http.ResponseWriter, r *http.Request) {
	endpoint := r.URL.Path
	ip := getIpAddressForRequest(r, state.trustedProxies)
	logReceivedRequest(r, ip)

	if !state.altchaVerifier.Enabled() {
		http.NotFound(w, r)
		return
	}

	challenge, err := state.altchaVerifier.NewChallenge()
	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to create altcha challenge", err, "endpoint", endpoint)
		return
	}

	payload, err := json.Marshal(challenge)
	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to marshal altcha challenge", err, "endpoint", endpoint)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(payload); err != nil {
		slog.Error("failed to write body to http response", "error", err)
	}
}

// handleEmbeddedAttestationChallenge hands out the one-time challenge an app
// attestation is bound to. Like the ALTCHA challenge it responds 404 when
// attestation is disabled, which the client reads as "send without one".
func handleEmbeddedAttestationChallenge(state *ServerState, w http.ResponseWriter, r *http.Request) {
	logReceivedRequest(r, getIpAddressForRequest(r, state.trustedProxies))

	if state.attestationVerifier == nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	challenge := map[string]string{"challenge": state.attestationVerifier.NewChallenge()}
	if err := json.NewEncoder(w).Encode(challenge); err != nil {
		slog.Error("failed to write body to http response", "error", err)
	}
}

// verifyAttestation checks the raw "attestation" field. Whatever is wrong with
// it, a panic in a certificate or CBOR parser included, comes back as an error:
// it must never cost the user their SMS.
func verifyAttestation(verifier attestation.Verifier, raw json.RawMessage, phone string) (platform string, err error) {
	platform = "none"
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("attestation check panicked: %v", r)
		}
	}()

	var a *attestation.Attestation
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return platform, fmt.Errorf("malformed attestation: %w", err)
		}
	}
	return verifier.Verify(a, phone)
}

func handleEmbeddedIssuanceSendSms(state *ServerState, w http.ResponseWriter, r *http.Request) {
	endpoint := r.URL.Path
	ip := getIpAddressForRequest(r, state.trustedProxies)
	logReceivedRequest(r, ip)

	defer closeRequestBody(r)

	r.Body = http.MaxBytesReader(w, r.Body, maxEmbeddedSendBodyBytes)
	bodyContent, err := io.ReadAll(r.Body)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorBadRequest, "failed to read body of send-sms request", err, "endpoint", endpoint)
		return
	}

	var body EmbeddedIssuance_SendSmsPayload
	err = json.Unmarshal(bodyContent, &body)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorInternal, "failed to parse json for body of send-sms request", err, "endpoint", endpoint)
		return
	}

	// The embedded path has no Turnstile captcha (the request comes from the
	// Yivi app, not the public web frontend). When the proof of work is enabled
	// it gates the send instead: the client must submit a solved challenge.
	//
	// Monitor mode verifies but still lets an unsolved send through (logged),
	// so the missing-solution rate can be watched while old apps roll over;
	// enforced mode rejects it. This is deliberately fail-closed under
	// enforcement: any verification error (including a SeenStore/Redis outage)
	// rejects the send rather than risking an unbounded SMS bill.
	switch state.altchaVerifier.State() {
	case altcha.Enforced:
		if err := state.altchaVerifier.Verify(body.Altcha); err != nil {
			respondWithErr(w, http.StatusBadRequest, ErrorInvalidCaptcha, "invalid altcha solution", err, "endpoint", endpoint)
			return
		}
	case altcha.Monitor:
		if err := state.altchaVerifier.Verify(body.Altcha); err != nil {
			slog.Warn("altcha verification failed, allowing send (monitor mode)",
				"event", "altcha_monitor_miss", "error", err, "endpoint", endpoint)
		}
	case altcha.Disabled:
		// no proof of work required
	}

	if !isAllowedEmbeddedPhone(body.PhoneNumber) {
		respondWithErr(w, http.StatusBadRequest, ErrorPhoneNumberNotAllowed, "phone number not allowed by embedded send policy", nil, "endpoint", endpoint, "phone", logging.MaskPhone(body.PhoneNumber))
		return
	}

	// App attestation never rejects a send by itself: old apps and devices
	// that cannot attest must keep working. Under enforcement those sends
	// share one small budget instead, so a script cannot send in bulk.
	unattested := false
	if state.attestationVerifier != nil {
		platform, err := verifyAttestation(state.attestationVerifier, body.Attestation, body.PhoneNumber)
		if err != nil {
			unattested = state.attestationEnforced
			slog.Warn("no valid app attestation",
				"event", "attestation_miss", "platform", platform, "error", err, "enforced", state.attestationEnforced, "endpoint", endpoint)
		} else {
			slog.Info("app attestation verified", "event", "attestation_ok", "platform", platform, "endpoint", endpoint)
		}
	}

	sendSms(state, w, endpoint, ip, body.PhoneNumber, body.Language, unattested)
}

// -----------------------------------------------------------------------------------

type SendSmsPayload struct {
	PhoneNumber string `json:"phone"`
	Language    string `json:"language"`
	Captcha     string `json:"captcha"`
}

func handleSendSms(state *ServerState, w http.ResponseWriter, r *http.Request) {
	endpoint := r.URL.Path
	ip := getIpAddressForRequest(r, state.trustedProxies)
	logReceivedRequest(r, ip)

	defer closeRequestBody(r)

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	bodyContent, err := io.ReadAll(r.Body)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorBadRequest, "failed to read body of send-sms request", err, "endpoint", endpoint)
		return
	}

	var body SendSmsPayload
	err = json.Unmarshal(bodyContent, &body)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorInternal, "failed to parse json for body of send-sms request", err, "endpoint", endpoint)
		return
	}

	// Return an erro when the captcha is nil or empty
	if body.Captcha == "" {
		respondWithErr(w, http.StatusBadRequest, ErrorInvalidCaptcha, "captcha is required", fmt.Errorf("captcha is empty"), "endpoint", endpoint)
		return
	}

	if !state.turnstileVerifier.Verify(body.Captcha, ip) {
		respondWithErr(w, http.StatusBadRequest, ErrorInvalidCaptcha, "invalid captcha", fmt.Errorf("captcha validation failed"), "endpoint", endpoint)
		return
	}

	sendSms(state, w, endpoint, ip, body.PhoneNumber, body.Language, false)
}

// sendSms runs the shared post-captcha pipeline: rate-limit the caller,
// generate and store a fresh token, build the localized message, send it,
// and respond 200 on success. Any failure writes the appropriate error
// response and returns. The captcha check (if any) is the caller's
// responsibility before invoking this helper. unattested marks an embedded
// send that must fit in the shared budget for sends without app attestation.
func sendSms(state *ServerState, w http.ResponseWriter, endpoint, ip, phone, language string, unattested bool) {
	// Reject malformed phone numbers before touching rate limiters or the
	// SMS backend, so we never attempt to send to a non-E.164 address.
	if !isValidE164(phone) {
		respondWithErr(w, http.StatusBadRequest, ErrorPhoneNumberFormat, "phone number is not valid E.164", nil, "endpoint", endpoint, "phone", logging.MaskPhone(phone))
		return
	}

	// Country allowlist and blocked spam ranges, checked before the rate
	// limiter and the SMS backend so blocked traffic costs nothing.
	if !isAllowedDestination(phone) {
		respondWithErr(w, http.StatusBadRequest, ErrorPhoneNumberNotAllowed, "phone number not allowed by send policy", nil, "endpoint", endpoint, "phone", logging.MaskPhone(phone))
		return
	}

	allow, timeout := state.sendSmsRateLimiter.Allow(ip, phone)

	if !allow {
		respondWithRateLimitErr(w, endpoint, ip, phone, timeout)
		return
	}

	// Checked last, so only a send that would really cost an SMS uses up the
	// shared budget.
	if unattested {
		allow, timeout, err := state.unattestedRateLimiter.Allow("unattested")
		if err != nil {
			// fail closed, like the limiters above
			allow, timeout = false, 30*time.Minute
		}
		if !allow {
			slog.Warn("rate limit exceeded", "limited_by", "unattested", "retry_after", timeout)
			respondWithRateLimitErr(w, endpoint, ip, phone, timeout)
			return
		}
	}

	token, err := state.tokenGenerator.GenerateToken()
	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to generate token", err, "endpoint", endpoint)
		return
	}

	err = state.tokenStorage.StoreToken(phone, token)

	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to store token", err, "endpoint", endpoint)
		return
	}

	message, err := createSmsMessage(state.smsTemplates, token, language)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorInternal, "failed to create sms", err, "endpoint", endpoint)
		return
	}

	slog.Info("sending sms",
		"endpoint", endpoint,
		"phone", logging.MaskPhone(phone),
		"language", language)
	err = state.smsSender.SendSms(phone, message)

	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorSendingSms, "failed to send sms", err, "endpoint", endpoint)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// -----------------------------------------------------------------------------------

type VerifyPayload struct {
	PhoneNumber string `json:"phone"`
	Token       string `json:"token"`
}

type VerifyResponse struct {
	Jwt           string `json:"jwt"`
	IrmaServerURL string `json:"irma_server_url"`
}

func handleVerify(state *ServerState, w http.ResponseWriter, r *http.Request) {
	endpoint := r.URL.Path
	ip := getIpAddressForRequest(r, state.trustedProxies)
	logReceivedRequest(r, ip)

	defer closeRequestBody(r)

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	bodyContent, err := io.ReadAll(r.Body)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorBadRequest, "failed to read body of verify request", err, "endpoint", endpoint)
		return
	}

	var body VerifyPayload
	err = json.Unmarshal(bodyContent, &body)
	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorInternal, "failed to parse body as json", err, "endpoint", endpoint)
		return
	}

	allow, timeout := state.verifyCodeRateLimiter.Allow(ip, body.PhoneNumber)

	if !allow {
		respondWithRateLimitErr(w, endpoint, ip, body.PhoneNumber, timeout)
		return
	}

	expectedToken, err := state.tokenStorage.RetrieveToken(body.PhoneNumber)

	if err != nil {
		respondWithErr(w, http.StatusBadRequest, ErrorCannotValidateToken, "no active token request", err, "endpoint", endpoint, "phone", logging.MaskPhone(body.PhoneNumber))
		return
	}

	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(expectedToken)) != 1 {
		attempts, attemptsErr := state.tokenStorage.IncrementFailedAttempts(body.PhoneNumber)
		if attemptsErr != nil {
			slog.Error("failed to increment failed-verify counter", "error", attemptsErr, "phone", logging.MaskPhone(body.PhoneNumber))
		} else if attempts >= MaxFailedAttempts {
			// Too many wrong submissions for this token: drop it so the
			// caller has to request a fresh one via /send.
			if err := state.tokenStorage.RemoveToken(body.PhoneNumber); err != nil {
				slog.Error("failed to invalidate token after max attempts", "error", err, "phone", logging.MaskPhone(body.PhoneNumber))
			}
		}
		respondWithErr(w, http.StatusUnauthorized, ErrorCannotValidateToken, "token incorrect", nil, "endpoint", endpoint, "phone", logging.MaskPhone(body.PhoneNumber))
		return
	}

	jwt, err := state.jwtCreator.CreateJwt(body.PhoneNumber)

	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to create JWT", err, "endpoint", endpoint)
		return
	}

	responseMessage := VerifyResponse{
		Jwt:           jwt,
		IrmaServerURL: state.irmaServerURL,
	}

	payload, err := json.Marshal(responseMessage)
	if err != nil {
		respondWithErr(w, http.StatusInternalServerError, ErrorInternal, "failed to marshal response message", err, "endpoint", endpoint)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(payload)
	if err != nil {
		slog.Error("failed to write body to http response", "error", err)
	}

	// can't really do anything about the error if it were to occur...
	err = state.tokenStorage.RemoveToken(body.PhoneNumber)
	if err != nil {
		slog.Error("error while removing token", "error", err, "phone", logging.MaskPhone(body.PhoneNumber))
	}
}

// -----------------------------------------------------------------------------------

// logReceivedRequest logs an incoming request with enough context
// (method, endpoint, client ip) to be useful for request tracing
func logReceivedRequest(r *http.Request, ip string) {
	slog.Info("received request",
		"method", r.Method,
		"endpoint", r.URL.Path,
		"ip", ip)
}

// getIpAddressForRequest resolves the client IP used for rate limiting.
//
// The X-Real-IP header is client-controlled, so it is only trusted when the
// request's direct peer (RemoteAddr) is one of the configured trusted
// proxies. In every other case the peer address is used.
func getIpAddressForRequest(r *http.Request, trustedProxies []*net.IPNet) string {
	remoteIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// RemoteAddr had no port (unusual); fall back to the raw value.
		remoteIP = r.RemoteAddr
	}

	if isTrustedProxy(remoteIP, trustedProxies) {
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			return realIP
		}
	}

	return remoteIP
}

// isTrustedProxy reports whether ip falls within any of the trusted-proxy
// CIDR ranges.
func isTrustedProxy(ip string, trustedProxies []*net.IPNet) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, cidr := range trustedProxies {
		if cidr != nil && cidr.Contains(parsed) {
			return true
		}
	}
	return false
}

func createSmsMessage(templates map[string]string, token, language string) (string, error) {
	if fmtString, ok := templates[language]; ok {
		return fmt.Sprintf(fmtString, token), nil
	}

	return "", fmt.Errorf("no template for language '%v'", language)
}

func closeRequestBody(r *http.Request) {
	if err := r.Body.Close(); err != nil {
		slog.Error("failed to close request body", "error", err)
	}
}

// respondWithRateLimitErr writes a 429 response with a Retry-After header and
// logs the relevant rate limiting context
func respondWithRateLimitErr(w http.ResponseWriter, endpoint, ip, phone string, timeout time.Duration) {
	// rounding so it doesn't show up weird on the client side
	roundedSecs := int(math.Round(timeout.Seconds()))
	w.Header().Set("Retry-After", fmt.Sprintf("%d", roundedSecs))
	respondWithErr(w, http.StatusTooManyRequests, ErrorRateLimit, "too many requests", nil,
		"endpoint", endpoint,
		"ip", ip,
		"phone", logging.MaskPhone(phone),
		"retry_after_seconds", roundedSecs)
}

func respondWithErr(w http.ResponseWriter, code int, responseBody string, logMsg string, e error, extras ...any) {
	args := []any{"status_code", code, "response_body", responseBody}
	if e != nil {
		args = append(args, "error", e)
	}
	args = append(args, extras...)
	// client errors (4xx) are expected operational events; only server
	// errors (5xx) should count towards the error-rate signal
	if code >= 500 {
		slog.Error(logMsg, args...)
	} else {
		slog.Warn(logMsg, args...)
	}
	w.WriteHeader(code)
	if _, err := w.Write([]byte(responseBody)); err != nil {
		slog.Error("failed to write body to http response", "error", err)
	}
}
