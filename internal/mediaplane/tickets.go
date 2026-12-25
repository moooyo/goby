package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// AuthorizeRequest validates the stateless HMAC capability ticket in r's query
// string against the request path, expiry, and in-memory revocation cache.
// Performs zero database round trips and zero filesystem stat checks.
func (s *Service) AuthorizeRequest(r *http.Request) (ticket.Claims, error) {
	if r == nil || r.URL == nil {
		return ticket.Claims{}, ErrUnauthorized
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return ticket.Claims{}, ErrUnauthorized
	}
	now := s.now()
	claims, err := s.signer.VerifyPath(tok, r.URL.Path, now)
	if err != nil {
		if errors.Is(err, ticket.ErrScopeMismatch) {
			return ticket.Claims{}, fmt.Errorf("%w: %v", ErrForbidden, err)
		}
		return ticket.Claims{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if s.revocations != nil && s.revocations.IsTicketRevoked(claims, now) {
		return ticket.Claims{}, ErrTicketRevoked
	}
	return claims, nil
}

// MintAssetTicket signs a short-TTL capability ticket for playback bootstrap.
// When claims.AllowedPrefix is empty, it defaults to "/media/v1/assets/{AssetID}/".
func (s *Service) MintAssetTicket(claims ticket.Claims, ttl time.Duration) (token string, signedPrefix string, err error) {
	if claims.AllowedPrefix == "" && claims.AssetID > 0 {
		claims.AllowedPrefix = fmt.Sprintf("/media/v1/assets/%d/", claims.AssetID)
	}
	tok, signed, err := s.signer.Sign(claims, s.now(), ttl)
	if err != nil {
		return "", "", err
	}
	return tok, signed.AllowedPrefix, nil
}

// MintScopedBlobTicket signs a compact per-object b1 capability ticket bound
// strictly to claims.BlobKey. When ttl >= 1 hour, expiry is aligned upward to
// a 1-hour bucket so repeated responses within the same bucket emit identical
// signed URLs for maximum browser immutable cache hit rate.
func (s *Service) MintScopedBlobTicket(claims ticket.BlobClaims, ttl time.Duration) (token string, expiresUnix int64, err error) {
	now := s.now().UTC()
	if ttl <= 0 {
		ttl = ticket.DefaultBlobTTL
	}
	if ttl > ticket.MaxTTL {
		ttl = ticket.MaxTTL
	}
	effTTL := ttl
	if ttl >= ticket.DefaultBlobBucket {
		exp := ticket.BucketedExpiry(now, ttl, ticket.DefaultBlobBucket)
		if exp.Sub(now) > ticket.MaxTTL {
			exp = exp.Add(-ticket.DefaultBlobBucket)
		}
		if d := exp.Sub(now); d > 0 {
			effTTL = d
		}
	}
	return s.signer.SignBlob(claims, now, effTTL)
}

// SignedBlobURL mints a per-object scoped b1 ticket for blobKey bound to raw
// custom-blob delivery and returns "/media/v1/blobs/{blobKey}?ticket={tok}".
func (s *Service) SignedBlobURL(blobKey string, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	claims.BlobKey = blobKey
	claims.Scope = ticket.BlobScopeRaw
	tok, _, err := s.MintScopedBlobTicket(claims, ttl)
	if err != nil {
		return "", err
	}
	return "/media/v1/blobs/" + blobKey + "?" + ticket.QueryParam + "=" + tok, nil
}

// SignedDerivedBlobURL mints a per-object scoped b1 ticket for blobKey bound to
// derived-blob delivery and returns "/media/v1/blobs/{blobKey}?store=derived&ticket={tok}".
func (s *Service) SignedDerivedBlobURL(blobKey string, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	claims.BlobKey = blobKey
	claims.Scope = ticket.BlobScopeDerived
	tok, _, err := s.MintScopedBlobTicket(claims, ttl)
	if err != nil {
		return "", err
	}
	return "/media/v1/blobs/" + blobKey + "?store=derived&" + ticket.QueryParam + "=" + tok, nil
}

// SignedSubtitleBlobURL mints a signed blob URL routed explicitly to the store
// holding blobKey: embedded subtitles always route to s.derivedBlobs; external
// subtitles check local s.derivedBlobs (sidecar subtitles) first when split
// stores are configured, otherwise routing to s.customBlobs (user uploads).
func (s *Service) SignedSubtitleBlobURL(ctx context.Context, blobKey string, isExternal bool, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	if !isExternal {
		return s.SignedDerivedBlobURL(blobKey, claims, ttl)
	}
	if s.derivedBlobs != nil && !media.SameBlobStore(s.customBlobs, s.derivedBlobs) {
		if _, err := s.derivedBlobs.Stat(ctx, blobKey); err == nil {
			return s.SignedDerivedBlobURL(blobKey, claims, ttl)
		}
	}
	return s.SignedBlobURL(blobKey, claims, ttl)
}

// SignedImageURL mints a per-object scoped b1 ticket for blobKey bound to the
// exact quantized image transform parameters and returns a quantized
// "/media/v1/images/{blobKey}?w=...&q=...&ticket={tok}" URL.
func (s *Service) SignedImageURL(blobKey string, maxW, maxH, quality int, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	qW := QuantizeImageDimension(maxW)
	qH := QuantizeImageDimension(maxH)
	qQ := 0
	if qW > 0 || qH > 0 {
		qQ = QuantizeImageQuality(quality)
	}
	claims.BlobKey = blobKey
	claims.Scope = ticket.ImageBlobScope(qW, qH, qQ, "")
	tok, _, err := s.MintScopedBlobTicket(claims, ttl)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.Grow(len(blobKey) + len(tok) + 48)
	sb.WriteString("/media/v1/images/")
	sb.WriteString(blobKey)
	sb.WriteByte('?')
	if qW > 0 {
		sb.WriteString("w=")
		sb.WriteString(strconv.Itoa(qW))
		sb.WriteByte('&')
	}
	if qH > 0 {
		sb.WriteString("h=")
		sb.WriteString(strconv.Itoa(qH))
		sb.WriteByte('&')
	}
	if qW > 0 || qH > 0 {
		sb.WriteString("q=")
		sb.WriteString(strconv.Itoa(qQ))
		sb.WriteByte('&')
	}
	sb.WriteString(ticket.QueryParam)
	sb.WriteByte('=')
	sb.WriteString(tok)
	return sb.String(), nil
}

// AuthorizeBlobRequest verifies a per-object scoped b1 blob ticket in r's query
// string against the exact blobKey (with empty endpoint scope) and checks the
// in-memory revocation cache with zero database round trips.
func (s *Service) AuthorizeBlobRequest(r *http.Request, blobKey string) (ticket.BlobClaims, error) {
	return s.AuthorizeBlobRequestScoped(r, blobKey, "")
}

// AuthorizeBlobRequestScoped verifies a per-object scoped b1 blob ticket in r's
// query string against both blobKey and expectedScope (such as BlobScopeRaw or
// ImageBlobScope) and checks the in-memory revocation cache with zero DB RTTs.
func (s *Service) AuthorizeBlobRequestScoped(r *http.Request, blobKey, expectedScope string) (ticket.BlobClaims, error) {
	if r == nil || r.URL == nil {
		return ticket.BlobClaims{}, ErrUnauthorized
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return ticket.BlobClaims{}, ErrUnauthorized
	}
	now := s.now()
	claims, err := s.signer.VerifyBlobScoped(tok, blobKey, expectedScope, now)
	if err != nil {
		if errors.Is(err, ticket.ErrScopeMismatch) {
			return ticket.BlobClaims{}, fmt.Errorf("%w: %v", ErrForbidden, err)
		}
		return ticket.BlobClaims{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if s.revocations != nil && s.revocations.IsTicketRevoked(claims.ToRevocationClaims(), now) {
		return ticket.BlobClaims{}, ErrTicketRevoked
	}
	return claims, nil
}

// SignedOriginalURLs mints one original-file ticket and returns explicit
// attachment and inline-playing URLs. Both require the caller's download grant.
func (s *Service) SignedOriginalURLs(assetID int64, claims ticket.Claims, ttl time.Duration) (downloadURL, playbackURL string, err error) {
	if assetID <= 0 {
		return "", "", ErrInvalidRequest
	}
	claims.AssetID = assetID
	claims.AllowDirect = true
	claims.AllowDownload = true
	tok, _, err := s.MintAssetTicket(claims, ttl)
	if err != nil {
		return "", "", err
	}
	prefix := fmt.Sprintf("/media/v1/assets/%d/", assetID)
	query := "?" + ticket.QueryParam + "=" + tok
	return prefix + "download" + query, prefix + "direct" + query, nil
}
