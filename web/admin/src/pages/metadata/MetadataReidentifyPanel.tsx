import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import type {
  AdminClient,
  CanonicalKind,
  MetadataCandidate,
  MetadataDocument,
} from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { formatConfidencePercent, formatItemKind, ITEM_KINDS } from './metadataHelpers';

export interface MetadataReidentifyPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  providers: string[];
  applyingKey: string | null;
  onRequestApplyCandidate: (candidate: MetadataCandidate, unlockAll: boolean) => void;
  onError: (message: string | null, toast?: boolean) => void;
}

export function MetadataReidentifyPanel({
  client,
  loadedDoc,
  providers,
  applyingKey,
  onRequestApplyCandidate,
  onError,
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
      onError('请输入要搜索的片名或关键词。');
      return;
    }
    let parsedYear: number | undefined;
    if (reidYear.trim()) {
      const y = Number.parseInt(reidYear.trim(), 10);
      if (!Number.isFinite(y) || y <= 0) {
        onError('搜索年份必须为有效的正整数。');
        return;
      }
      parsedYear = y;
    }
    setReidSearching(true);
    onError(null);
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
      const msg = err instanceof Error ? err.message : '搜索在线元数据提供方失败。';
      onError(msg, true);
    } finally {
      setReidSearching(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">在线识别与刮削</h2>
          <p className="panel-subtitle">
            从已配置的在线提供方检索候选条目，并将匹配结果应用到条目 <code>#{loadedDoc.item_id}</code>。应用后，已锁定的字段默认保持不变。
          </p>
        </div>
      </div>

      <form className="inline-form" onSubmit={handleSearchProviders}>
        <div className="field field-grow">
          <label htmlFor="reid-query">搜索片名</label>
          <input
            id="reid-query"
            className="input"
            type="text"
            placeholder="输入电影、剧集或单集名称…"
            value={reidQuery}
            onChange={(e) => setReidQuery(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="reid-provider">数据提供方</label>
          <select
            id="reid-provider"
            className="select"
            value={reidProvider}
            onChange={(e) => setReidProvider(e.target.value)}
          >
            <option value="">全部提供方（{providers.length}）</option>
            {providers.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="reid-kind">条目类型</label>
          <select
            id="reid-kind"
            className="select"
            value={reidKind}
            onChange={(e) => setReidKind(e.target.value as CanonicalKind | '')}
          >
            <option value="">全部类型</option>
            {ITEM_KINDS.map((k) => (
              <option key={k} value={k}>
                {formatItemKind(k)}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="reid-year">年份</label>
          <input
            id="reid-year"
            className="input mono"
            type="number"
            min={1888}
            step={1}
            placeholder="2024"
            value={reidYear}
            onChange={(e) => setReidYear(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="reid-language">语言</label>
          <input
            id="reid-language"
            className="input"
            type="text"
            placeholder="zh-CN、en-US"
            value={reidLanguage}
            onChange={(e) => setReidLanguage(e.target.value)}
          />
        </div>

        <button
          type="submit"
          className="btn btn-primary"
          disabled={reidSearching || !reidQuery.trim()}
        >
          <AdminIcon name="search" size={15} />
          {reidSearching ? '搜索中…' : '搜索候选'}
        </button>
      </form>

      <div className="checkbox-group">
        <label className="checkbox-row">
          <input
            type="checkbox"
            checked={reidUnlockAll}
            onChange={(e) => setReidUnlockAll(e.target.checked)}
          />
          <span>应用前解锁全部已锁定字段（使用在线结果覆盖手动修改）</span>
        </label>
      </div>

      {reidHasSearched && (
        reidCandidates.length === 0 ? (
          <div className="muted-mono">
            未在提供方中找到与「{reidQuery.trim()}」匹配的候选结果。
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
                        <span className="muted-mono">（{cand.original_title}）</span>
                      ) : null}
                    </div>
                    {cand.overview && (
                      <div className="muted-mono candidate-overview">
                        {cand.overview.length > 180
                          ? `${cand.overview.slice(0, 180)}…`
                          : cand.overview}
                      </div>
                    )}
                  </div>
                  <div className="search-result-meta candidate-actions">
                    <span className="badge badge-acc">{cand.provider}</span>
                    {cand.kind ? (
                      <span className="badge badge-neutral">{formatItemKind(cand.kind)}</span>
                    ) : null}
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
                      {applying ? '应用中…' : '应用匹配'}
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
