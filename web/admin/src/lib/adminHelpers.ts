// Pure, side-effect-free admin UX logic helpers shared between React pages and unit tests.

import { AdminApiError } from '../api/adminClient.ts';
import { mbpsInputToBps } from './presets.ts';
import type {
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
  UpdateUserPolicyRequest,
  UserRole,
} from '../api/adminClient.ts';

export interface ExternalIdsParseResult {
  value: Record<string, string> | undefined;
  errors: string[];
}

/**
 * Strictly parse newline-delimited external ID entries ("provider=id").
 * Rejects malformed lines missing '=', missing a key, or missing a value instead of
 * silently dropping them.
 */
export function parseExternalIdsStrict(raw: string): ExternalIdsParseResult {
  const out: Record<string, string> = {};
  const errors: string[] = [];
  const lines = raw.split(/\r?\n/);

  for (let idx = 0; idx < lines.length; idx++) {
    const trimmed = lines[idx].trim();
    if (!trimmed) {
      continue;
    }
    const lineNo = idx + 1;
    const eq = trimmed.indexOf('=');
    if (eq === -1) {
      errors.push(`Line ${lineNo}: missing "=" separator (expected key=value, got "${trimmed}").`);
      continue;
    }
    const key = trimmed.slice(0, eq).trim();
    const value = trimmed.slice(eq + 1).trim();
    if (!key) {
      errors.push(`Line ${lineNo}: external ID provider key before "=" cannot be empty.`);
      continue;
    }
    if (!value) {
      errors.push(`Line ${lineNo}: external ID value after "=" for "${key}" cannot be empty.`);
      continue;
    }
    out[key] = value;
  }

  return {
    value: Object.keys(out).length > 0 ? out : undefined,
    errors,
  };
}

export type LibraryAccessMode = 'all' | 'restricted';

export interface UserPolicyFormValues {
  role: UserRole;
  maxBitrateMbps: string;
  maxActiveSessions: string;
  allowTranscode: boolean;
  allowDownload: boolean;
  maxParentalRating: string;
  blockedTags: string;
  libraryAccessMode: LibraryAccessMode;
  allowedLibraryIds: number[];
}

export type PolicyPayloadBuildResult =
  | { ok: true; request: UpdateUserPolicyRequest }
  | { ok: false; error: string };

/**
 * Build a validated UpdateUserPolicyRequest from UsersPage form state.
 * - Automatically sends clear_max_parental=true when the user previously had a
 *   parental rating limit and the admin selects Unlimited (blank).
 * - Prevents silent escalation to unrestricted access when restricted library mode
 *   is chosen with zero libraries selected.
 */
export function buildUserPolicyUpdateRequest(
  originalMaxParentalRating: number | null | undefined,
  values: UserPolicyFormValues,
): PolicyPayloadBuildResult {
  const maxBitrate = mbpsInputToBps(values.maxBitrateMbps);
  if (maxBitrate === null) {
    return {
      ok: false,
      error: 'Max bitrate (Mbps) must be a valid non-negative number (or blank for unlimited).',
    };
  }

  const maxSessions = Number.parseInt(values.maxActiveSessions.trim() || '0', 10);
  if (!Number.isFinite(maxSessions) || maxSessions < 0) {
    return {
      ok: false,
      error: 'Max active sessions must be a non-negative integer.',
    };
  }

  if (values.libraryAccessMode === 'restricted' && values.allowedLibraryIds.length === 0) {
    return {
      ok: false,
      error:
        'Select at least one library when restricting library access, or choose "All libraries (unrestricted)".',
    };
  }

  const blockedTags = values.blockedTags
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0);

  const allowedLibraries =
    values.libraryAccessMode === 'all'
      ? []
      : [...values.allowedLibraryIds].sort((a, b) => a - b);

  const request: UpdateUserPolicyRequest = {
    role: values.role,
    max_bitrate_bps: maxBitrate,
    max_active_sessions: maxSessions,
    allow_transcode: values.allowTranscode,
    allow_download: values.allowDownload,
    blocked_tags: blockedTags,
    allowed_libraries: allowedLibraries,
  };

  const trimmedRating = values.maxParentalRating.trim();
  const hadParentalLimit =
    originalMaxParentalRating !== undefined && originalMaxParentalRating !== null;

  if (trimmedRating === '') {
    if (hadParentalLimit) {
      request.clear_max_parental = true;
    }
  } else {
    const parsedRating = Number.parseInt(trimmedRating, 10);
    if (!Number.isFinite(parsedRating) || parsedRating < 0) {
      return {
        ok: false,
        error: 'Max parental rating must be a non-negative integer.',
      };
    }
    request.max_parental_rating = parsedRating;
  }

  return { ok: true, request };
}

export interface WebhookErrorClassification {
  shouldLogout: boolean;
  message: string;
}

/**
 * Classify errors from POST /admin/v1/webhooks/ingest.
 * A 401 when a custom X-Webhook-Token was supplied means the webhook secret was rejected
 * and must NOT sign out the active administrator Bearer session.
 */
export function classifyWebhookIngestError(
  err: unknown,
  webhookTokenInput: string,
): WebhookErrorClassification {
  const usedCustomToken = webhookTokenInput.trim().length > 0;
  if (err instanceof AdminApiError && err.status === 401) {
    if (usedCustomToken) {
      return {
        shouldLogout: false,
        message: 'Webhook token rejected (401)',
      };
    }
    return {
      shouldLogout: true,
      message: err.message || 'Administrator session unauthorized (401).',
    };
  }
  return {
    shouldLogout: false,
    message: err instanceof Error ? err.message : 'Failed to trigger webhook ingest.',
  };
}

/**
 * Pick the highest-severity non-zero Media Health diagnostics category for
 * OverviewPage's "Inspect Media Health" CTA.
 */
export function pickPrimaryDiagnosticsCategory(
  summary: MediaDiagnosticsSummary | null | undefined,
): MediaDiagnosticsCategory {
  if (!summary) {
    return 'unmatched';
  }
  if (summary.probe_failed_assets > 0) {
    return 'probe_failed';
  }
  if (summary.missing_assets > 0) {
    return 'missing_files';
  }
  if (summary.unmatched_items > 0) {
    return 'unmatched';
  }
  if (summary.missing_artwork_items > 0) {
    return 'missing_artwork';
  }
  if (summary.probe_pending_assets > 0) {
    return 'probe_pending';
  }
  if (summary.duplicate_groups > 0) {
    return 'duplicates';
  }
  return 'unmatched';
}
