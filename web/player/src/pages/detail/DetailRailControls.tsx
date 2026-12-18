import { useCallback, useEffect, useRef, useState } from 'react';
import { Icon } from '../../components/Icons';

export function useDetailRail(itemCount: number) {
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
  }, [itemCount, updateEdges]);

  function move(direction: -1 | 1) {
    const node = rail.current;
    if (!node) return;
    const reduceMotion = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    node.scrollBy({ left: direction * node.clientWidth * 0.8, behavior: reduceMotion ? 'instant' : 'smooth' });
  }
  return { rail, edges, move, updateEdges };
}

export function DetailRailControls({ id, previousLabel, nextLabel, edges, move }: {
  id: string;
  previousLabel: string;
  nextLabel: string;
  edges: { previous: boolean; next: boolean };
  move: (direction: -1 | 1) => void;
}) {
  if (!edges.previous && !edges.next) return null;
  return (
    <div className="detail-recommendations-controls">
      <button type="button" aria-label={previousLabel} aria-controls={id} disabled={!edges.previous} onClick={() => move(-1)}><Icon name="back" size={17} /></button>
      <button type="button" aria-label={nextLabel} aria-controls={id} disabled={!edges.next} onClick={() => move(1)}><Icon name="chevronRight" size={17} /></button>
    </div>
  );
}
