import { ApiError, authenticatedRequest } from './api';
import type { RequestOptions } from './api';
import {
  parseDetachedMetadataRestoreReport,
  parseDetachedMetadataStatus,
  parseDetachedMetadataSyncReport,
} from './detachedMetadata';
import type {
  DetachedMetadataRestoreConflictPolicy,
  DetachedMetadataRestoreReport,
  DetachedMetadataStatus,
  DetachedMetadataSyncDirection,
  DetachedMetadataSyncReport,
} from './detachedMetadata';

export type {
  DetachedMetadataBucketStats,
  DetachedMetadataRestoreConflictPolicy,
  DetachedMetadataRestoreReport,
  DetachedMetadataStatus,
  DetachedMetadataSyncBucketSummary,
  DetachedMetadataSyncDirection,
  DetachedMetadataSyncIssue,
  DetachedMetadataSyncReport,
} from './detachedMetadata';

function invalidResponse(): ApiError {
  return new ApiError('The server returned an invalid response. Please try again.', {
    status: 200,
    code: 'invalid_response',
  });
}

export const detachedMetadataApi = {
  async getStatus(options: RequestOptions = {}): Promise<DetachedMetadataStatus> {
    const result = await authenticatedRequest<unknown>('/detached-metadata/status', options);
    const parsed = parseDetachedMetadataStatus(result);
    if (!parsed) throw invalidResponse();
    return parsed;
  },

  async previewSync(
    direction: DetachedMetadataSyncDirection,
    options: RequestOptions = {},
  ): Promise<DetachedMetadataSyncReport> {
    const result = await authenticatedRequest<unknown>('/detached-metadata/sync/preview', {
      ...options,
      method: 'POST',
      body: { Direction: direction },
    });
    const parsed = parseDetachedMetadataSyncReport(result, direction, true);
    if (!parsed) throw invalidResponse();
    return parsed;
  },

  async applySync(
    direction: DetachedMetadataSyncDirection,
    options: RequestOptions = {},
  ): Promise<DetachedMetadataSyncReport> {
    const result = await authenticatedRequest<unknown>('/detached-metadata/sync', {
      ...options,
      method: 'POST',
      body: { Direction: direction },
    });
    const parsed = parseDetachedMetadataSyncReport(result, direction, false);
    if (!parsed) throw invalidResponse();
    return parsed;
  },

  async prepareExportDownload(options: RequestOptions = {}): Promise<string> {
    const path = '/detached-metadata/backup/export';
    const response = await authenticatedRequest<Response>(path, { ...options, method: 'HEAD' });
    const disposition = response.headers.get('Content-Disposition');
    if (response.status !== 200 || !disposition || !/^attachment(?:\s*;|$)/i.test(disposition)) {
      throw invalidResponse();
    }
    return `/admin/v1${path}`;
  },

  async importArchive(
    file: File,
    conflictPolicy: DetachedMetadataRestoreConflictPolicy,
    options: RequestOptions = {},
  ): Promise<DetachedMetadataRestoreReport> {
    if (!(file instanceof File) || !Number.isSafeInteger(file.size) || file.size < 1) {
      throw new ApiError('Choose a complete, nonempty detached metadata archive (.tar.gz).', {
        code: 'invalid_input',
      });
    }
    const query = new URLSearchParams({ ConflictPolicy: conflictPolicy });
    const result = await authenticatedRequest<unknown>(`/detached-metadata/backup/import?${query}`, {
      ...options,
      method: 'POST',
      rawBody: file,
      headers: { 'Content-Type': 'application/octet-stream' },
    });
    const parsed = parseDetachedMetadataRestoreReport(result, conflictPolicy);
    if (!parsed) throw invalidResponse();
    return parsed;
  },
};
