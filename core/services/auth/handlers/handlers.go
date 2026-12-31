package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/mailsettings"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// Handler holds dependencies for auth HTTP handlers.
type Handler struct {
	Store  *store.Store
	Valkey valkey.Client
	// Ended is the installation's record of sessions that ended before their expiry.
	Ended              *endedsessions.Record
	JWTSecret          []byte
	JWTRefreshSecret   []byte
	GoogleClientID     string
	GoogleClientSecret string
	BaseURL            string
	SMTPHost           string
	SMTPPort           string
	FromEmail          string
	SMTPUser           string
	SMTPPass           string
	// SMTPSettingsDir is the mounted mail login of the installation; it wins over the SMTP fields above.
	SMTPSettingsDir string
}

// --- Request / Response types ---

type magicLinkRequest struct {
	Email string `json:"email"`
}

type verifyRequest struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type googleCallbackRequest struct {
	Code        string `json:"code"`
	RedirectURI string `json:"redirect_uri"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type logoutRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type tokenResponse struct {
	AccessToken  string      `json:"token"`
	RefreshToken string      `json:"refresh_token"`
	User         *store.User `json:"user"`
}

type googleTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
}

type googleUserInfo struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
}

// --- Endpoints ---

// GoogleLogin constructs the Google OAuth authorization URL and returns it as JSON.
func (h *Handler) GoogleLogin(w http.ResponseWriter, r *http.Request) {
	redirectURI := r.URL.Query().Get("redirect_uri")
	if redirectURI == "" {
		redirectURI = h.BaseURL + "/auth/google/callback"
	}

	// Generate CSRF state token and store in Valkey (10 min TTL).
	state := uuid.New().String()
	ctx := r.Context()
	key := "oauth-state:" + state
	cmd := h.Valkey.B().Set().Key(key).Value("1").Ex(10 * time.Minute).Build()
	if err := h.Valkey.Do(ctx, cmd).Error(); err != nil {
		slog.Error("failed to store oauth state", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	params := url.Values{
		"client_id":     {h.GoogleClientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {"openid email profile"},
		"state":         {state},
		"access_type":   {"offline"},
		"prompt":        {"consent"},
	}

	authURL := "https://accounts.google.com/o/oauth2/v2/auth?" + params.Encode()
	respond.OK(w, map[string]string{"url": authURL})
}

// Magic link brute-force hardening (#81):
//   - Code TTL reduced from 15m → 5m (smaller attack window).
//   - Max 5 wrong verify attempts per code; the 6th wrong attempt invalidates
//     the code (deletes `magic:<email>` and `magic:<email>:attempts`).
//   - Per-IP leaky bucket: at most `magicRateMax` verify attempts per
//     `magicRateWindow` per source IP.
const (
	// magicCodeTTL — how long an issued 6-digit sign-in code stays valid.
	//
	// This MUST match what the funnel tells the customer ("Codes expire after
	// 10 minutes", CheckoutStep.svelte) and what the console PIN path uses
	// (`pinTTL`, products/catalyst/bootstrap/api/internal/handler/pinstore.go).
	// It was 5 minutes behind a page that promised 10 — see
	// magic_code_ttl_test.go for why the constant moved rather than the copy.
	// Callers must never restate this as a literal; use magicCodeExpiresInSec.
	magicCodeTTL     = 10 * time.Minute
	magicMaxAttempts = 5
	magicRateMax     = 10 // verify requests per IP per window
	// magicIssueRateMax — send/resend requests per IP per window. The sign-in
	// page offers a "Send a new code" control (an expired code used to be a
	// dead end), and every press composes an email to an address the caller
	// chose, so this path needs its own ceiling. Set above what a real person
	// clicks and far below anything useful for flooding a mailbox.
	magicIssueRateMax = 5
	magicRateWindow   = 1 * time.Minute
)

// magicCodeExpiresInSec is the code lifetime in whole seconds, as reported to
// the client so the sign-in page can render the real expiry instead of a
// hardcoded sentence. Returning it is what keeps the promise and the constant
// from drifting apart again.
func magicCodeExpiresInSec() int { return int(magicCodeTTL.Seconds()) }

// addressRefusal is the sentence for an address the identity server would not
// take, so that a customer reads it at the first step and not after the
// payment. Somebody who has signed in with such an address before still gets a
// code: that is how the person reaches the order and corrects its address.
func addressRefusal(ctx context.Context, email string, lookup func(context.Context, string) (*store.User, error)) (string, error) {
	refusal := orgname.CheckAddress(email)
	if refusal == "" {
		return "", nil
	}
	user, err := lookup(ctx, email)
	if err != nil {
		return "", err
	}
	if user != nil {
		return "", nil
	}
	return refusal, nil
}

// SendMagicLink generates a 6-digit code, stores it in Valkey, and emails it.
func (h *Handler) SendMagicLink(w http.ResponseWriter, r *http.Request) {
	var req magicLinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if req.Email == "" {
		respond.Error(w, http.StatusBadRequest, "email is required")
		return
	}

	// Cap issuance per source IP before composing any mail — see
	// magicIssueRateMax. Counted in its own bucket so a resend never consumes
	// the verify allowance the customer needs immediately afterwards.
	if err := h.checkMagicRateLimit(r.Context(), "issue", clientIP(r), magicIssueRateMax); err != nil {
		respond.Error(w, http.StatusTooManyRequests, "too many code requests, please try again in a minute")
		return
	}

	refusal, err := addressRefusal(r.Context(), req.Email, h.Store.GetUserByEmail)
	if err != nil {
		slog.Error("failed to look up the person of an address", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if refusal != "" {
		respond.JSON(w, http.StatusBadRequest, map[string]string{"error": "email-invalid", "detail": refusal})
		return
	}

	code, err := generateCode()
	if err != nil {
		slog.Error("failed to generate code", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Store code in Valkey with a short TTL. A fresh code resets any prior
	// attempt counter so a legitimate user who re-requested isn't locked out
	// by stale failures against the old code.
	ctx := r.Context()
	key := "magic:" + req.Email
	attemptsKey := key + ":attempts"
	cmd := h.Valkey.B().Set().Key(key).Value(code).Ex(magicCodeTTL).Build()
	if err := h.Valkey.Do(ctx, cmd).Error(); err != nil {
		slog.Error("failed to store magic code", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Clear any prior attempts — the old code is gone.
	h.Valkey.Do(ctx, h.Valkey.B().Del().Key(attemptsKey).Build())

	// Send email with the code.
	if err := h.sendCodeEmail(req.Email, code); err != nil {
		slog.Error("failed to send magic link email", "error", err, "email", req.Email)
		respond.Error(w, http.StatusInternalServerError, "failed to send email")
		return
	}

	// Report the real expiry so the page renders the truth. The client falls
	// back to its own constant if this is absent (an older server), so the
	// field is additive and safe for a rolling deploy.
	respond.OK(w, map[string]any{
		"message":        "check your email",
		"expires_in_sec": magicCodeExpiresInSec(),
	})
}

// VerifyMagicLink validates the code and issues tokens.
func (h *Handler) VerifyMagicLink(w http.ResponseWriter, r *http.Request) {
	var req verifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if req.Email == "" || req.Code == "" {
		respond.Error(w, http.StatusBadRequest, "email and code are required")
		return
	}

	ctx := r.Context()
	ip := clientIP(r)

	// Per-IP leaky bucket — blocks a single host from racing through the
	// 10^6 code space regardless of which email it targets. The gateway's
	// per-IP rate limiter is bypassed when XFF is spoofable, so we enforce
	// here as well; the direct TCP peer is the fallback.
	if err := h.checkMagicRateLimit(ctx, "verify", ip, magicRateMax); err != nil {
		respond.Error(w, http.StatusTooManyRequests, "too many attempts, please try again later")
		return
	}

	key := "magic:" + req.Email
	attemptsKey := key + ":attempts"

	// Retrieve stored code from Valkey.
	getCmd := h.Valkey.B().Get().Key(key).Build()
	storedCode, err := h.Valkey.Do(ctx, getCmd).ToString()
	if err != nil {
		respond.Error(w, http.StatusUnauthorized, "invalid or expired code")
		return
	}
	if storedCode != req.Code {
		// Count the wrong attempt. On the Nth wrong attempt, invalidate the
		// code entirely — further guesses fall through to "invalid or
		// expired" regardless of what they send.
		attempts, countErr := h.Valkey.Do(ctx,
			h.Valkey.B().Incr().Key(attemptsKey).Build()).ToInt64()
		if attempts == 1 {
			// First failure — align TTL with the code so we don't leak
			// counter state after the code is gone.
			h.Valkey.Do(ctx,
				h.Valkey.B().Expire().Key(attemptsKey).Seconds(int64(magicCodeTTL.Seconds())).Build())
		}
		if attempts >= magicMaxAttempts {
			h.Valkey.Do(ctx, h.Valkey.B().Del().Key(key).Build())
			h.Valkey.Do(ctx, h.Valkey.B().Del().Key(attemptsKey).Build())
			respond.Error(w, http.StatusUnauthorized, "code invalidated after too many attempts")
			return
		}
		// The same answer as the console's sign-in: a stable code for the page
		// and the attempts that are left.
		refusal := map[string]any{"error": "pin-invalid", "detail": "code incorrect"}
		if countErr != nil {
			// An uncounted attempt gets no number: a guess would mislead.
			slog.Warn("wrong sign-in code not counted", "error", countErr)
		} else {
			refusal["attemptsRemaining"] = magicMaxAttempts - attempts
		}
		respond.JSON(w, http.StatusUnauthorized, refusal)
		return
	}

	// Delete code + attempt counter after successful verification.
	h.Valkey.Do(ctx, h.Valkey.B().Del().Key(key).Build())
	h.Valkey.Do(ctx, h.Valkey.B().Del().Key(attemptsKey).Build())

	// Find or create user.
	user, err := h.findOrCreateUser(ctx, req.Email, "", "")
	if err != nil {
		slog.Error("failed to find or create user", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Issue tokens.
	resp, err := h.issueTokens(ctx, user, uuid.New().String())
	if err != nil {
		slog.Error("failed to issue tokens", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	respond.OK(w, resp)
}

// RefreshToken rotates the refresh token and issues new access + refresh tokens.
func (h *Handler) RefreshToken(w http.ResponseWriter, r *http.Request) {
	var req refreshRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.RefreshToken == "" {
		respond.Error(w, http.StatusBadRequest, "refresh_token is required")
		return
	}

	ctx := r.Context()
	tokenHash := hashToken(req.RefreshToken)

	userID, err := h.Store.ValidateRefreshToken(ctx, tokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		respond.Error(w, http.StatusUnauthorized, "invalid or expired refresh token")
		return
	}
	if err != nil {
		slog.Error("refresh: the refresh token cannot be looked up", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	sid := signInOf(req.RefreshToken)
	if sid == "" {
		sid = uuid.New().String()
	} else if err := h.Ended.Check(ctx, wholeSignIn(sid)); errors.Is(err, endedsessions.ErrEnded) {
		respond.Error(w, http.StatusUnauthorized, "session ended")
		return
	} else if err != nil {
		slog.Error("refresh: the record of ended sessions cannot be read", "error", err)
		middleware.RespondSessionCheckUnavailable(w)
		return
	}

	// Delete old token (rotation). One that stays could be used again.
	if err := h.Store.DeleteRefreshToken(ctx, tokenHash); err != nil {
		slog.Error("refresh: the used refresh token cannot be removed", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	user, err := h.Store.GetUserByID(ctx, userID)
	if err != nil || user == nil {
		respond.Error(w, http.StatusUnauthorized, "user not found")
		return
	}

	resp, err := h.issueTokens(ctx, user, sid)
	if err != nil {
		slog.Error("failed to issue tokens", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	respond.OK(w, resp)
}

// GoogleCallback exchanges an authorization code for tokens and user info.
func (h *Handler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	var req googleCallbackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Code == "" || req.RedirectURI == "" {
		respond.Error(w, http.StatusBadRequest, "code and redirect_uri are required")
		return
	}

	ctx := r.Context()

	// Exchange code for access token.
	tokenResp, err := h.exchangeGoogleCode(req.Code, req.RedirectURI)
	if err != nil {
		slog.Error("google token exchange failed", "error", err)
		respond.Error(w, http.StatusBadRequest, "failed to exchange code")
		return
	}

	// Fetch user info from Google.
	userInfo, err := h.fetchGoogleUserInfo(tokenResp.AccessToken)
	if err != nil {
		slog.Error("google userinfo fetch failed", "error", err)
		respond.Error(w, http.StatusBadRequest, "failed to fetch user info")
		return
	}

	// Look up by provider first, then by email for merging.
	user, err := h.Store.FindUserByProvider(ctx, "google", userInfo.ID)
	if err != nil {
		slog.Error("failed to find user by provider", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if user == nil {
		// Try matching by email for account merging.
		user, err = h.findOrCreateUser(ctx, userInfo.Email, userInfo.Name, userInfo.Picture)
		if err != nil {
			slog.Error("failed to find or create user", "error", err)
			respond.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}

	// Link Google provider to user.
	if err := h.Store.UpsertAuthProvider(ctx, user.ID, "google", userInfo.ID); err != nil {
		slog.Error("failed to upsert auth provider", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Issue tokens.
	resp, err := h.issueTokens(ctx, user, uuid.New().String())
	if err != nil {
		slog.Error("failed to issue tokens", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	respond.OK(w, resp)
}

// Login authenticates a user with email + password (for admin login).
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if req.Email == "" || req.Password == "" {
		respond.Error(w, http.StatusBadRequest, "email and password are required")
		return
	}

	user, err := h.Store.VerifyPassword(r.Context(), req.Email, req.Password)
	if err != nil {
		slog.Error("login verify failed", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if user == nil {
		respond.Error(w, http.StatusUnauthorized, "invalid email or password")
		return
	}

	resp, err := h.issueTokens(r.Context(), user, uuid.New().String())
	if err != nil {
		slog.Error("failed to issue tokens", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Return in the format the admin app expects. Admin now also stores the
	// refresh_token so silent refresh works there (#84); unchanged for any
	// callers that ignore the extra field.
	respond.OK(w, map[string]any{
		"token":         resp.AccessToken,
		"refresh_token": resp.RefreshToken,
		"user":          resp.User,
	})
}

// GetMe returns the authenticated user's profile.
func (h *Handler) GetMe(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	user, err := h.Store.GetUserByID(r.Context(), userID)
	if err != nil || user == nil {
		respond.Error(w, http.StatusNotFound, "user not found")
		return
	}

	respond.OK(w, map[string]any{"user": user})
}

// AdminGetUser returns a user by ID. Superadmin role required — used by
// notification service (and potentially other internal services) to
// enrich event payloads with owner email / name without introducing a
// direct DB coupling. Never expose on the public gateway.
func (h *Handler) AdminGetUser(w http.ResponseWriter, r *http.Request) {
	if middleware.RoleFromContext(r.Context()) != "superadmin" {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "id is required")
		return
	}
	user, err := h.Store.GetUserByID(r.Context(), id)
	if err != nil {
		slog.Error("admin get user failed", "id", id, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to get user")
		return
	}
	if user == nil {
		respond.Error(w, http.StatusNotFound, "user not found")
		return
	}
	respond.OK(w, map[string]any{"user": user})
}

// Logout ends the sign-in of the presented refresh token: every access token
// given under it is refused from now on, and the refresh token is removed. The
// access token of the request, if there is one, names the sign-in too: the
// refresh token may already have been used up by somebody who holds a copy.
//
// The record is written before the refresh token is removed, so a failure
// leaves the caller able to try again; it is answered as an error.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	var req logoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	presented, hasPresented := h.presentedSession(r)
	if req.RefreshToken == "" && !hasPresented {
		respond.Error(w, http.StatusBadRequest, "refresh_token is required")
		return
	}

	ctx := r.Context()
	tokenHash := hashToken(req.RefreshToken)
	_, err := h.Store.ValidateRefreshToken(ctx, tokenHash)
	known := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Error("sign-out: the refresh token cannot be looked up", "error", err)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	var sessions []endedsessions.Session
	if sid := signInOf(req.RefreshToken); known && sid != "" {
		sessions = append(sessions, wholeSignIn(sid))
	}
	if hasPresented {
		sessions = append(sessions, presented)
	}
	for _, session := range sessions {
		if err := h.Ended.End(ctx, session); err != nil {
			slog.Error("sign-out: the session cannot be ended", "error", err)
			middleware.RespondSessionCheckUnavailable(w)
			return
		}
	}

	if known {
		if err := h.Store.DeleteRefreshToken(ctx, tokenHash); err != nil {
			slog.Error("sign-out: the refresh token cannot be removed", "error", err)
			respond.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	respond.OK(w, map[string]string{"message": "logged out"})
}

// LogoutAll revokes every refresh token for the authenticated user so a
// stolen token on another device can't keep the session alive after the
// primary device signs out (#88), and ends every session the user holds now.
// Requires a valid access token — the JWT middleware extracts the user from
// it. The refresh tokens go first: the caller's own access token must stay
// good for a second try until they are gone.
func (h *Handler) LogoutAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := middleware.UserIDFromContext(ctx)
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := h.Store.DeleteUserRefreshTokens(ctx, userID); err != nil {
		slog.Error("failed to revoke user refresh tokens", "error", err, "user_id", userID)
		respond.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// One name, one write: the address, which the user's control-plane
	// sessions carry as well as these tokens. It reaches those sessions where
	// the control plane reads the same store; the parent's has its own.
	claims, _ := middleware.ClaimsFromContext(ctx)
	person, _ := claims["email"].(string)
	if person == "" {
		person = userID
	}
	if err := h.Ended.EndPerson(ctx, person); err != nil {
		slog.Error("failed to end the user's sessions", "error", err, "user_id", userID)
		middleware.RespondSessionCheckUnavailable(w)
		return
	}
	respond.OK(w, map[string]string{"message": "all sessions signed out"})
}

// refreshTokenLife is the longest time a sign-in can be carried on without
// its user: the life of a refresh token.
const refreshTokenLife = endedsessions.SignInLife

// signInOf returns the id of the sign-in that a refresh token belongs to
// ("<sign-in>.<random>"), or "" for a token given before sign-ins had one.
func signInOf(refreshToken string) string {
	sid, _, found := strings.Cut(refreshToken, ".")
	if !found {
		return ""
	}
	return sid
}

// wholeSignIn is the sign-in sid with all its tokens. Its end is remembered as
// long as a refresh token lives, so that no copy of one brings it back.
func wholeSignIn(sid string) endedsessions.Session {
	return endedsessions.Session{ID: endedsessions.SignIn(sid), Expires: time.Now().Add(refreshTokenLife)}
}

// presentedSession returns the session of the access token in the request. An
// expired token counts: it is still proof of who asks to sign out.
func (h *Handler) presentedSession(r *http.Request) (endedsessions.Session, bool) {
	raw, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		return endedsessions.Session{}, false
	}
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return h.JWTSecret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithoutClaimsValidation())
	if err != nil || claims["typ"] != "session" {
		return endedsessions.Session{}, false
	}
	if sid, _ := claims["sid"].(string); sid != "" {
		return wholeSignIn(sid), true
	}
	return endedsessions.OfToken(raw, claims), true
}

// --- Helpers ---

// checkMagicRateLimit enforces a per-IP leaky bucket on /auth/verify.
// Returns nil if the call is allowed, non-nil (and the caller should 429) if
// the IP has exceeded `magicRateMax` in the current `magicRateWindow`.
// We use Valkey's INCR + EXPIRE pattern: first hit sets the window, each hit
// increments, caller decides after N. If Valkey is unreachable we fail OPEN
// (log + allow) — the alternative is to block legitimate traffic on a cache
// blip, which is worse than the marginal brute-force risk.
// bucket names the leaky bucket ("verify" or "issue") so the two magic-code
// paths are counted separately — a customer legitimately re-requesting a code
// must not eat the allowance they need to then type it in.
func (h *Handler) checkMagicRateLimit(ctx context.Context, bucket, ip string, max int) error {
	if ip == "" {
		return nil
	}
	key := "ratelimit:magic-" + bucket + ":" + ip
	n, err := h.Valkey.Do(ctx, h.Valkey.B().Incr().Key(key).Build()).ToInt64()
	if err != nil {
		slog.Warn("magic rate-limit incr failed, failing open", "bucket", bucket, "error", err)
		return nil
	}
	if n == 1 {
		h.Valkey.Do(ctx,
			h.Valkey.B().Expire().Key(key).Seconds(int64(magicRateWindow.Seconds())).Build())
	}
	if n > int64(max) {
		return fmt.Errorf("rate limited: %d > %d", n, max)
	}
	return nil
}

// clientIP returns the best-effort client IP from the request.
// Prefers X-Forwarded-For (gateway sets this, first hop wins) and falls back
// to the direct TCP peer. The gateway strips spoofed XFF before forwarding,
// so trusting it here is safe in our topology.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// First entry is the original client; remaining entries are the
		// chain of proxies.
		if comma := strings.IndexByte(xff, ','); comma > 0 {
			return strings.TrimSpace(xff[:comma])
		}
		return strings.TrimSpace(xff)
	}
	if xr := r.Header.Get("X-Real-IP"); xr != "" {
		return strings.TrimSpace(xr)
	}
	host := r.RemoteAddr
	if colon := strings.LastIndexByte(host, ':'); colon > 0 {
		host = host[:colon]
	}
	return host
}

// findOrCreateUser retrieves a user by email, creating one if it doesn't exist.
func (h *Handler) findOrCreateUser(ctx context.Context, email, name, avatarURL string) (*store.User, error) {
	user, err := h.Store.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if user != nil {
		return user, nil
	}
	return h.Store.CreateUser(ctx, email, name, avatarURL, "member")
}

// issueTokens creates a JWT access token and a refresh token, persisting the refresh token in the DB.
//
// Claim shape mirrors core/services/shared/auth/claims.go so downstream
// consumers (sandbox-controller, newapi bridge, MCP server) parse the
// same fields regardless of which service minted the token.
//
// Wave 1b: org_id / groups / capabilities are emitted as omitempty
// fields. Today this auth-service has no Keycloak federation path so
// the fields stay empty on tokens it mints — Keycloak-issued access
// tokens (catalyst-api session path) carry the populated claims via
// the realm's `org` protocolMapper added in the same PR. Wave 4 wires
// the per-user capability projection here.
//
// sid names the sign-in: both tokens carry it, a refresh hands it on, and a
// sign-out ends all of them by it.
func (h *Handler) issueTokens(ctx context.Context, user *store.User, sid string) (*tokenResponse, error) {
	now := time.Now()

	// Access token: 15 minutes.
	accessClaims := jwt.MapClaims{
		"sub":   user.ID,
		"email": user.Email,
		"role":  user.Role,
		"iat":   now.Unix(),
		"exp":   now.Add(15 * time.Minute).Unix(),
		"typ":   "session",
		"sid":   sid,
		// Wave 1b cross-service claim shape (see
		// core/services/shared/auth/claims.go). Fields are emitted only
		// when populated so existing /auth/me consumers that don't
		// expect them ignore the absence cleanly.
		// org_id, groups, capabilities: populated once auth-service
		// learns to federate against Keycloak (Wave 4).
	}
	accessToken := jwt.NewWithClaims(jwt.SigningMethodHS256, accessClaims)
	accessStr, err := accessToken.SignedString(h.JWTSecret)
	if err != nil {
		return nil, fmt.Errorf("sign access token: %w", err)
	}

	// Refresh token: the sign-in and a random UUID, stored hashed in DB.
	refreshRaw := sid + "." + uuid.New().String()
	refreshHash := hashToken(refreshRaw)
	expiresAt := now.Add(refreshTokenLife)

	if err := h.Store.StoreRefreshToken(ctx, user.ID, refreshHash, expiresAt); err != nil {
		return nil, fmt.Errorf("store refresh token: %w", err)
	}

	return &tokenResponse{
		AccessToken:  accessStr,
		RefreshToken: refreshRaw,
		User:         user,
	}, nil
}

// hashToken returns the hex-encoded SHA-256 hash of a token string.
func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// generateCode returns a cryptographically random 6-digit string.
func generateCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// mailLogin returns the mail login for one send and the TLS settings that
// belong to it.
//
// With SMTPSettingsDir (every Sovereign) the login is the one the
// installation's own mail server wrote, read now. Its host is the server's
// public mail name, so the certificate is verified against it, as the console
// API does for its sign-in mail. Without the directory (the parent, or an
// installation that sends through an outside relay) the SMTP_* variables apply.
// A relay's certificate is verified too; only the parent's cluster-internal
// Service name, which no public certificate carries, is not.
func (h *Handler) mailLogin() (mailsettings.Settings, *tls.Config, error) {
	if h.SMTPSettingsDir != "" {
		login, err := mailsettings.Load(h.SMTPSettingsDir)
		if err != nil {
			return mailsettings.Settings{}, nil, err
		}
		return login, &tls.Config{ServerName: login.Host, MinVersion: tls.VersionTLS12}, nil
	}
	inCluster := strings.HasSuffix(h.SMTPHost, ".svc.cluster.local")
	return mailsettings.Settings{
		Host: h.SMTPHost, Port: h.SMTPPort, From: h.FromEmail, User: h.SMTPUser, Password: h.SMTPPass,
	}, &tls.Config{ServerName: h.SMTPHost, MinVersion: tls.VersionTLS12, InsecureSkipVerify: inCluster}, nil //nolint:gosec // G402: the parent alone, unchanged: a cluster-internal name no public certificate carries
}

// codeMessage composes the sign-in mail. The mail server relays it as
// composed, so every header a receiving server judges is written here: the
// sender's own domain in the Message-ID, the date, the MIME type, and the mark
// of a mail no person wrote (RFC 3834).
func codeMessage(from, to, code string) string {
	return strings.Join([]string{
		"Date: " + time.Now().Format(time.RFC1123Z),
		"From: " + from,
		"To: " + to,
		"Subject: Your login code",
		"Message-ID: " + mailsettings.NewMessageID(from),
		"Auto-Submitted: auto-generated",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		"Your login code: " + code,
		"",
	}, "\r\n")
}

// sendCodeEmail delivers the magic link code via SMTP.
// Uses a custom SMTP client to set a proper EHLO hostname (scratch containers lack /etc/hostname)
// and authenticates with PLAIN when SMTP_USER/SMTP_PASS are configured.
func (h *Handler) sendCodeEmail(to, code string) error {
	login, tlsConfig, err := h.mailLogin()
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(login.Host, login.Port)
	msg := codeMessage(login.From, to, code)

	conn, err := smtp.Dial(addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer conn.Close()

	if err := conn.Hello(mailsettings.SenderDomain(login.From)); err != nil {
		return fmt.Errorf("smtp ehlo: %w", err)
	}
	if login.User != "" && login.Password != "" {
		// Upgrade to TLS before sending credentials (STARTTLS on port 587).
		if err := conn.StartTLS(tlsConfig); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
		auth := smtp.PlainAuth("", login.User, login.Password, login.Host)
		if err := conn.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := conn.Mail(login.From); err != nil {
		return fmt.Errorf("smtp mail: %w", err)
	}
	if err := conn.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt: %w", err)
	}
	w, err := conn.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	return conn.Quit()
}

// exchangeGoogleCode exchanges an authorization code for Google tokens.
func (h *Handler) exchangeGoogleCode(code, redirectURI string) (*googleTokenResponse, error) {
	data := url.Values{
		"code":          {code},
		"client_id":     {h.GoogleClientID},
		"client_secret": {h.GoogleClientSecret},
		"redirect_uri":  {redirectURI},
		"grant_type":    {"authorization_code"},
	}

	resp, err := http.PostForm("https://oauth2.googleapis.com/token", data)
	if err != nil {
		return nil, fmt.Errorf("google token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("google token error (status %d): %s", resp.StatusCode, body)
	}

	var tokenResp googleTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return nil, fmt.Errorf("decode google token: %w", err)
	}
	return &tokenResp, nil
}

// fetchGoogleUserInfo retrieves the authenticated user's profile from Google.
func (h *Handler) fetchGoogleUserInfo(accessToken string) (*googleUserInfo, error) {
	req, err := http.NewRequest("GET", "https://www.googleapis.com/oauth2/v2/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("google userinfo request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("google userinfo error (status %d): %s", resp.StatusCode, body)
	}

	var info googleUserInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decode google userinfo: %w", err)
	}
	return &info, nil
}
