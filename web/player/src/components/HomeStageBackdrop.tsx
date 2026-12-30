import { useLayoutEffect, useRef, useState } from 'react';
import { api, safeResolveMediaUrl, type ItemSummary } from '../lib/api.ts';
import { readArtworkAccent } from '../lib/artworkAccent.ts';
import { backgroundSource } from '../lib/stagePreferences.ts';
import { StageMediaPreview } from './StageMediaPreview';

type Layer = { src: string; poster: boolean };

export function HomeStageBackdrop({ item, mode = 'featured', onAccent }: {
  item?: ItemSummary;
  mode?: 'featured' | 'strip';
  onAccent?: (accent: string | undefined) => void;
}) {
  const [unavailable, setUnavailable] = useState<{ item: number; urls: string[] }>();
  const [art, setArt] = useState<{ current?: Layer; previous?: Layer }>({});
  const targetImage = useRef<HTMLImageElement>(null);
  const failed = unavailable?.item === item?.id ? unavailable?.urls : undefined;
  const backdrop = item?.backdrop_url && !failed?.includes(item.backdrop_url) ? item.backdrop_url : undefined;
  const poster = item?.poster_url && !failed?.includes(item.poster_url) ? item.poster_url : undefined;
  const preferPoster = backgroundSource.useValue() === 'poster';
  const signedUrl = preferPoster ? poster ?? backdrop : backdrop ?? poster;
  const usingPoster = Boolean(poster && signedUrl === poster);
  const source = safeResolveMediaUrl(api, signedUrl) ?? '';
  const accentCallback = useRef(onAccent);
  accentCallback.current = onAccent;

  function reveal(image: HTMLImageElement) {
    if (!source || image !== targetImage.current || !image.naturalWidth) return;
    setArt((current) => current.current?.src === source ? current : {
      current: { src: source, poster: usingPoster }, previous: current.current,
    });
    if (accentCallback.current) accentCallback.current(readArtworkAccent(image));
  }

  useLayoutEffect(() => {
    if (!source) {
      setArt((current) => current.current ? {} : current);
      accentCallback.current?.(undefined);
      return;
    }
    const image = targetImage.current;
    if (image?.complete) reveal(image);
  }, [source, item?.id, usingPoster]);

  const layers = !source ? [] : [...new Map(
    [art.previous, art.current, { src: source, poster: usingPoster }]
      .flatMap((layer) => layer ? [[layer.src, layer] as const] : []),
  ).values()];

  const hasItem = Boolean(item);

  return (
    <StageMediaPreview className="home-backdrop" itemId={item?.kind === 'movie' || item?.kind === 'series' || item?.kind === 'episode' || item?.kind === 'other' ? item?.id : undefined}>
      {layers.map(({ src, poster: isPoster }) => (
        <img
          key={src}
          ref={src === source ? targetImage : undefined}
          src={src}
          alt=""
          fetchPriority={src === source ? 'high' : undefined}
          decoding="async"
          className={`${isPoster ? 'home-art--poster ' : ''}${art.current?.src === src ? 'home-art--active' : art.previous?.src === src ? 'home-art--prior' : ''}`}
          onLoad={src === source ? (event) => reveal(event.currentTarget) : undefined}
          onError={src === source && item && signedUrl ? () => setUnavailable({ item: item.id, urls: [...(failed ?? []), signedUrl] }) : undefined}
          onAnimationEnd={src === art.current?.src ? (event) => {
            if (event.animationName === 'home-art-enter') {
              setArt((current) => current.current?.src === src && current.previous ? { current: current.current } : current);
            }
          } : undefined}
        />
      ))}
      <div className="background-scrim" />
      <div className={`background-vignette${mode === 'featured' && hasItem ? ' is-visible' : ''}`} />
      <div className={`background-glow${hasItem ? ' is-visible' : ''}`} />
      <div className={`background-rail-gradient${mode === 'strip' && hasItem ? ' is-visible' : ''}`} />
      <div className="background-rail-dim" />
    </StageMediaPreview>
  );
}
