import { useId } from 'react';
import { DetailRailControls, useDetailRail } from './DetailRailControls.tsx';
import { MediaCard } from '../../components/MediaCard';
import { PosterPreviewProvider } from '../../components/PosterPreview';
import type { ItemSummary } from '../../lib/api.ts';

export function DetailRecommendationsShelf({ items, onOpenItem, onPlayItem }: {
  items: ItemSummary[];
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number) => void;
}) {
  const railId = useId();
  const { rail, edges, move, updateEdges } = useDetailRail(items.length);

  return (
    <section className="detail-recommendations" aria-label="相似推荐">
      <div className="detail-secondary-heading">
        <h2>相似推荐</h2>
        <DetailRailControls id={railId} previousLabel="上一组相似影片" nextLabel="下一组相似影片" edges={edges} move={move} />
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
