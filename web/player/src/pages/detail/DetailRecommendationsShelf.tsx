import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { Icon } from '../../components/Icons';
import { MediaCard } from '../../components/MediaCard';
import { PosterPreviewProvider } from '../../components/PosterPreview';
import type { ItemSummary } from '../../lib/api.ts';

export function DetailRecommendationsShelf({ items, onOpenItem, onPlayItem }: {
  items: ItemSummary[];
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number) => void;
}) {
  const railId = useId();
  const rail = useRef<HTMLDivElement>(null);
  const [edges, setEdges] = useState({ previous: false, next: false });
  const updateEdges = useCallback(() => {
    const node = rail.current;
    if (!node) return;
    const previous = node.scrollLeft > 1;
    const next = node.scrollLeft + node.clientWidth < node.scrollWidth - 1;
    setEdges((current) => current.previous === previous && current.next === next ? current : { previous, next });
  }, []);
  useEffect(() => {
    if (!rail.current) return;
    const observer = new ResizeObserver(updateEdges);
    observer.observe(rail.current);
    updateEdges();
    return () => observer.disconnect();
  }, [items.length, updateEdges]);

  function move(direction: -1 | 1) {
    const node = rail.current;
    if (!node) return;
    const reduceMotion = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    node.scrollBy({ left: direction * node.clientWidth * 0.8, behavior: reduceMotion ? 'instant' : 'smooth' });
  }

  return (
    <section className="detail-recommendations" aria-label="相似推荐">
      <div className="detail-secondary-heading">
        <h2>相似推荐</h2>
        {(edges.previous || edges.next) && (
          <div className="detail-recommendations-controls">
            <button type="button" aria-label="上一组相似影片" aria-controls={railId} disabled={!edges.previous} onClick={() => move(-1)}><Icon name="back" size={17} /></button>
            <button type="button" aria-label="下一组相似影片" aria-controls={railId} disabled={!edges.next} onClick={() => move(1)}><Icon name="chevronRight" size={17} /></button>
          </div>
        )}
      </div>
      <PosterPreviewProvider>
        <div id={railId} ref={rail} className="detail-recommendations-rail" onScroll={updateEdges}>
          {items.map((item) => (
            <MediaCard key={item.id} item={item} language="zh-CN" onSelect={onOpenItem} onQuickPlay={(entry) => onPlayItem(entry.id)} />
          ))}
        </div>
      </PosterPreviewProvider>
    </section>
  );
}
