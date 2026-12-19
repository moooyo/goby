import { useCallback, useEffect, useRef, useState } from 'react';
import { Icon } from '../../components/Icons';

export function useDetailRail(itemCount: number) {
  const rail = useRef<HTMLDivElement>(null);
  const [edges, setEdges] = useState({ previous: false, next: false });
  const updateEdges = useCallback(() => {
    const node = rail.current;
    if (!node) return;
    const previous = node.scrollLeft > 2;
    const next = node.scrollLeft + node.clientWidth < node.scrollWidth - 2;
    setEdges((current) => (current.previous === previous && current.next === next ? current : { previous, next }));
  }, []);
  useEffect(() => {
    if (!rail.current) return;
    const observer = new ResizeObserver(updateEdges);
    observer.observe(rail.current);
    updateEdges();
    return () => observer.disconnect();
  }, [itemCount, updateEdges]);

  const move = useCallback((direction: -1 | 1) => {
    const node = rail.current;
    if (!node) return;
    const reduceMotion = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    node.scrollBy({ left: direction * node.clientWidth * 0.75, behavior: reduceMotion ? 'instant' : 'smooth' });
  }, []);

  return { rail, edges, move, updateEdges };
}

export function DetailRailControls({ id, previousLabel, nextLabel, edges, move, arrowClassName = 'detail-rail-arrow' }: {
  id: string;
  previousLabel: string;
  nextLabel: string;
  edges: { previous: boolean; next: boolean };
  move: (direction: -1 | 1) => void;
  arrowClassName?: string;
}) {
  if (!edges.previous && !edges.next) return null;
  return (
    <>
      {edges.previous && (
        <button type="button" className={`${arrowClassName} is-left`} aria-label={previousLabel} aria-controls={id}
          onClick={() => move(-1)}>
          <Icon name="back" size={20} />
        </button>
      )}
      {edges.next && (
        <button type="button" className={`${arrowClassName} is-right`} aria-label={nextLabel} aria-controls={id}
          onClick={() => move(1)}>
          <Icon name="chevronRight" size={20} />
        </button>
      )}
    </>
  );
}
