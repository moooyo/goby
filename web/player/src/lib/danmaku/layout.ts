import type { DanmakuAppearance } from './appearance.ts';
import type { DanmakuComment } from './source.ts';

const SCROLL_SECONDS = 7;
const FIXED_SECONDS = 3.5;
const DENSITY = {
  low: { lanes: 3, gap: 64 },
  normal: { lanes: 7, gap: 20 },
  high: { lanes: 12, gap: 10 },
} satisfies Record<DanmakuAppearance['density'], { lanes: number; gap: number }>;

type LayoutOptions = Pick<
  DanmakuAppearance,
  'speed' | 'density' | 'showScrolling' | 'showTop' | 'showBottom' | 'blockedKeywords'
> & {
  scrollAreaHeight?: number;
  bottomBaseline?: number;
};

function normalizeText(text: string): string {
  return text.normalize('NFKC').toLowerCase();
}

interface PlacedComment {
  comment: DanmakuComment;
  y: number;
  width: number;
  endsAt: number;
}

export class DanmakuLayout {
  private cursor = 0;
  private active: PlacedComment[] = [];
  private scrollLanes: number[];
  private topLane = 0;
  private bottomLane = 0;
  private bottomBaseline: number;
  private readonly speed: number;
  private readonly scrollWindow: number;
  private readonly comments: readonly DanmakuComment[];
  private readonly width: number;
  private readonly height: number;
  private readonly lineHeight: number;
  private readonly laneGap: number;
  private readonly visibleModes: Record<DanmakuComment['mode'], boolean>;
  private readonly blockedWords: readonly string[];

  constructor(
    comments: readonly DanmakuComment[],
    width: number,
    height: number,
    lineHeight: number,
    {
      speed = 1,
      density = 'normal',
      showScrolling = true,
      showTop = true,
      showBottom = true,
      blockedKeywords = '',
      scrollAreaHeight,
      bottomBaseline,
    }: Partial<LayoutOptions> = {},
  ) {
    this.comments = comments;
    this.width = width;
    this.height = height;
    this.lineHeight = lineHeight;
    this.speed = (width * speed) / SCROLL_SECONDS;
    this.scrollWindow = (2 * SCROLL_SECONDS) / speed;
    this.laneGap = DENSITY[density].gap;
    this.visibleModes = { scroll: showScrolling, top: showTop, bottom: showBottom };
    this.blockedWords = [
      ...new Set(
        blockedKeywords
          .split('\n')
          .map((word) => normalizeText(word).trim())
          .filter(Boolean),
      ),
    ];
    this.bottomBaseline = Math.max(lineHeight, Math.min(height, bottomBaseline ?? height));
    const scrollHeight = Math.max(0, Math.min(height, scrollAreaHeight ?? height));
    const effectiveScrollBottom = showBottom
      ? Math.min(scrollHeight, this.bottomBaseline - lineHeight)
      : scrollHeight;
    const availableScrollHeight = effectiveScrollBottom - (showTop ? lineHeight : 0);
    const lanes = Math.max(
      0,
      Math.min(DENSITY[density].lanes, Math.floor(availableScrollHeight / lineHeight)),
    );
    this.scrollLanes = Array<number>(lanes).fill(0);
  }

  /**
   * Updates the bottom fixed danmaku baseline in place (e.g. when subtitles shift)
   * without rebuilding active scrolling lanes. Returns true if the baseline changed.
   */
  setBottomBaseline(nextBaseline: number): boolean {
    const clamped = Math.max(this.lineHeight, Math.min(this.height, nextBaseline));
    if (Math.abs(clamped - this.bottomBaseline) < 0.5) return false;
    this.bottomBaseline = clamped;
    return true;
  }

  seek(time: number): void {
    this.active = [];
    this.scrollLanes.fill(0);
    this.topLane = this.bottomLane = 0;
    // Rebuild only the active window after seeking, not all preceding comments.
    const start = time - Math.max(this.scrollWindow, FIXED_SECONDS);
    let low = 0;
    let high = this.comments.length;
    while (low < high) {
      const mid = (low + high) >>> 1;
      if (this.comments[mid]!.time < start) low = mid + 1;
      else high = mid;
    }
    this.cursor = low;
  }

  frame(time: number, measure: (text: string) => number) {
    this.active = this.active.filter(({ endsAt }) => endsAt > time);
    while (this.cursor < this.comments.length) {
      const comment = this.comments[this.cursor]!;
      if (comment.time > time) break;
      this.cursor++;
      if (!this.visibleModes[comment.mode]) continue;
      const scrolling = comment.mode === 'scroll';
      if (!scrolling && this.height < this.lineHeight) continue;
      const lane = scrolling ? this.scrollLanes.findIndex((free) => free <= comment.time) : -1;
      if (scrolling && lane < 0) continue;
      if (!scrolling && (comment.mode === 'top' ? this.topLane : this.bottomLane) > comment.time) {
        continue;
      }
      if (comment.time + (scrolling ? this.scrollWindow : FIXED_SECONDS) <= time) continue;
      if (this.blockedWords.length) {
        const normalized = normalizeText(comment.text);
        if (this.blockedWords.some((word) => normalized.includes(word))) continue;
      }
      const width = Math.min(this.width - 8, measure(comment.text));
      const endsAt =
        comment.time + (scrolling ? (this.width + width) / this.speed : FIXED_SECONDS);
      if (endsAt <= time) continue;
      if (scrolling) this.scrollLanes[lane] = comment.time + (width + this.laneGap) / this.speed;
      else if (comment.mode === 'top') this.topLane = endsAt;
      else this.bottomLane = endsAt;
      const y = scrolling
        ? (lane + (this.visibleModes.top ? 1.5 : 0.5)) * this.lineHeight
        : comment.mode === 'top'
          ? this.lineHeight / 2
          : Math.max(this.lineHeight / 2, this.bottomBaseline - this.lineHeight / 2);
      this.active.push({ comment, y, width, endsAt });
    }
    return this.active.map(({ comment, y, width }) => ({
      comment,
      y:
        comment.mode === 'bottom'
          ? Math.max(this.lineHeight / 2, this.bottomBaseline - this.lineHeight / 2)
          : y,
      width,
      x:
        comment.mode === 'scroll'
          ? this.width - (time - comment.time) * this.speed
          : (this.width - width) / 2,
    }));
  }
}
