import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type {
  AdminClient,
  CanonicalKind,
  MetadataCandidate,
  MetadataDocument,
} from '../../api/adminClient';
import { formatConfidencePercent, ITEM_KINDS } from './metadataHelpers';

export interface MetadataReidentifyPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  providers: string[];
  applyingKey: string | null;
  onRequestApplyCandidate: (candidate: MetadataCandidate, unlockAll: boolean) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearNotice: () => void;
  onUnauthorized: () => void;
}

export function MetadataReidentifyPanel({
  client,
  loadedDoc,
  providers,
  applyingKey,
  onRequestApplyCandidate,
  onError,
  onClearNotice,
  onUnauthorized,
}: MetadataReidentifyPanelProps) {
  const [reidProvider, setReidProvider] = useState('');
  const [reidQuery, setReidQuery] = useState(loadedDoc.metadata.title ?? '');
  const [reidYear, setReidYear] = useState(
    loadedDoc.metadata.release_year ? String(loadedDoc.metadata.release_year) : '',
  );
  const [reidKind, setReidKind] = useState<CanonicalKind | ''>(
    (loadedDoc.metadata.kind as CanonicalKind) || '',
  );
  const [reidLanguage, setReidLanguage] = useState('');
  const [reidUnlockAll, setReidUnlockAll] = useState(false);
  const [reidCandidates, setReidCandidates] = useState<MetadataCandidate[]>([]);
  const [brokenCandidatePosters, setBrokenCandidatePosters] = useState<Record<string, boolean>>({});
  const [reidSearching, setReidSearching] = useState(false);
  const [reidHasSearched, setReidHasSearched] = useState(false);

  // Sync default query fields whenever loadedDoc refreshes (manual edit / scrape / import).
  useEffect(() => {
    setReidQuery(loadedDoc.metadata.title ?? '');
    setReidYear(loadedDoc.metadata.release_year ? String(loadedDoc.metadata.release_year) : '');
    setReidKind((loadedDoc.metadata.kind as CanonicalKind) || '');
  }, [loadedDoc]);

  async function handleSearchProviders(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = reidQuery.trim();
    if (!trimmed) {
      onError('Enter a title or query to search metadata providers.');
      return;
    }
    let parsedYear: number | undefined;
    if (reidYear.trim()) {
      const y = Number.parseInt(reidYear.trim(), 10);
      if (!Number.isFinite(y) || y <= 0) {
        onError('Provider search year must be a positive integer.');
        return;
      }
      parsedYear = y;
    }
    setReidSearching(true);
    onError(null);
    onClearNotice();
    setBrokenCandidatePosters({});
    try {
      const res = await client.searchMetadataCandidates(trimmed, {
        kind: reidKind || undefined,
        year: parsedYear,
        provider: reidProvider || undefined,
        language: reidLanguage.trim() || undefined,
      });
      setReidCandidates(res.candidates ?? []);
      setReidHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to search metadata providers.';
      onError(msg, true);
    } finally {
      setReidSearching(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Search &amp; Re-Identify</h2>
          <p className="panel-subtitle">
            Query registered built-in or HTTP metadata providers via{' '}
            <code>GET /admin/v1/metadata/search</code> and apply a match to item{' '}
            <code>#{loadedDoc.item_id}</code> via{' '}
            <code>POST /admin/v1/items/&#123;itemId&#125;/metadata/scrape</code>.
          </p>
        </div>
      </div>

      <form className="inline-form" onSubmit={handleSearchProviders}>
        <div className="field field-grow">
          <label htmlFor="reid-query">Provider Search Query</label>
          <input
            id="reid-query"
            type="text"
            placeholder="Title to search across metadata providers..."
            value={reidQuery}
            onChange={(e) => setReidQuery(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="reid-provider">Provider</label>
          <select
            id="reid-provider"
            value={reidProvider}
            onChange={(e) => setReidProvider(e.target.value)}
          >
            <option value="">All providers ({providers.length})</option>
            {providers.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="reid-kind">Kind</label>
          <select
            id="reid-kind"
            value={reidKind}
            onChange={(e) => setReidKind(e.target.value as CanonicalKind | '')}
          >
            <option value="">Any kind</option>
            {ITEM_KINDS.map((k) => (
              <option key={k} value={k}>
                {k}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="reid-year">Year</label>
          <input
            id="reid-year"
            type="number"
            min={1888}
            step={1}
            placeholder="2024"
            value={reidYear}
            onChange={(e) => setReidYear(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="reid-language">Language</label>
          <input
            id="reid-language"
            type="text"
            placeholder="en-US, zh-CN"
            value={reidLanguage}
            onChange={(e) => setReidLanguage(e.target.value)}
          />
        </div>

        <button
          type="submit"
          className="btn btn-primary"
          disabled={reidSearching || !reidQuery.trim()}
        >
          {reidSearching ? 'Searching...' : 'Search'}
        </button>
      </form>

      <div className="checkbox-group">
        <label className="checkbox-row">
          <input
            type="checkbox"
            checked={reidUnlockAll}
            onChange={(e) => setReidUnlockAll(e.target.checked)}
          />
          <span>Unlock all locked fields before applying match</span>
        </label>
      </div>

      {reidHasSearched && (
        reidCandidates.length === 0 ? (
          <div className="muted-mono">
            No provider candidates matched &ldquo;{reidQuery.trim()}&rdquo;.
          </div>
        ) : (
          <div className="search-results-list candidate-results-list" role="list">
            {reidCandidates.map((cand) => {
              const candKey = `${cand.provider}:${cand.external_id}`;
              const applying = applyingKey === candKey;
              const confidence = formatConfidencePercent(cand.confidence);
              const showPoster = Boolean(cand.poster_url && !brokenCandidatePosters[candKey]);
              return (
                <div key={candKey} className="search-result-item candidate-row" role="listitem">
                  {showPoster ? (
                    <img
                      src={cand.poster_url}
                      alt=""
                      className="candidate-poster"
                      loading="lazy"
                      onError={() =>
                        setBrokenCandidatePosters((prev) => ({ ...prev, [candKey]: true }))
                      }
                    />
                  ) : (
                    <div className="poster-placeholder candidate-poster" aria-hidden="true">
                      —
                    </div>
                  )}
                  <div className="candidate-body">
                    <div className="search-result-title">
                      {cand.title}
                      {cand.original_title && cand.original_title !== cand.title ? (
                        <span className="muted-mono"> ({cand.original_title})</span>
                      ) : null}
                    </div>
                    {cand.overview && (
                      <div className="muted-mono candidate-overview">
                        {cand.overview.length > 180
                          ? `${cand.overview.slice(0, 180)}...`
                          : cand.overview}
                      </div>
                    )}
                  </div>
                  <div className="search-result-meta candidate-actions">
                    <span className="badge badge-acc">{cand.provider}</span>
                    {cand.kind ? <span className="badge badge-neutral">{cand.kind}</span> : null}
                    {cand.year ? <span className="muted-mono">{cand.year}</span> : null}
                    {confidence && (
                      <span className={`badge ${confidence.badgeClass}`}>{confidence.label}</span>
                    )}
                    <span className="muted-mono">{cand.external_id}</span>
                    <button
                      type="button"
                      className="btn btn-primary btn-sm"
                      disabled={applyingKey !== null}
                      onClick={() => onRequestApplyCandidate(cand, reidUnlockAll)}
                    >
                      {applying ? 'Applying...' : 'Apply Match'}
                    </button>
                  </div>
                </div>
              );
            })}
          </div>
        )
      )}
    </div>
  );
}
