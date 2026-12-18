import type { DanmakuComment } from './source.ts';

const SCROLL_SECONDS = 7;
const FIXED_SECONDS = 3.5;
const LANE_GAP = 20;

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
  private readonly speed: number;
  private readonly scrollWindow: number;
  private readonly comments: readonly DanmakuComment[];
  private readonly width: number;
  private readonly height: number;
  private readonly lineHeight: number;

  constructor(comments: readonly DanmakuComment[], width: number, height: number, lineHeight: number, speedMultiplier = 1) {
    this.comments = comments;
    this.width = width;
    this.height = height;
    this.lineHeight = lineHeight;
    this.speed = width * speedMultiplier / SCROLL_SECONDS;
    this.scrollWindow = 2 * SCROLL_SECONDS / speedMultiplier;
    const lanes = Math.max(0, Math.min(7, Math.floor(height / lineHeight) - 2));
    this.scrollLanes = Array<number>(lanes).fill(0);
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
      const scrolling = comment.mode === 'scroll';
      const lane = scrolling ? this.scrollLanes.findIndex((free) => free <= comment.time) : -1;
      if (this.height < this.lineHeight * 2 || (scrolling && lane < 0)) continue;
      if (!scrolling && (comment.mode === 'top' ? this.topLane : this.bottomLane) > comment.time) continue;
      if (comment.time + (scrolling ? this.scrollWindow : FIXED_SECONDS) <= time) continue;
      const width = Math.min(this.width - 8, measure(comment.text));
      const endsAt = comment.time + (scrolling ? (this.width + width) / this.speed : FIXED_SECONDS);
      if (endsAt <= time) continue;
      if (scrolling) this.scrollLanes[lane] = comment.time + (width + LANE_GAP) / this.speed;
      else if (comment.mode === 'top') this.topLane = endsAt;
      else this.bottomLane = endsAt;
      const y = scrolling ? (lane + 1.5) * this.lineHeight :
        comment.mode === 'top' ? this.lineHeight / 2 : this.height - this.lineHeight / 2;
      this.active.push({ comment, y, width, endsAt });
    }
    return this.active.map(({ comment, y, width }) => ({
      comment, y, width,
      x: comment.mode === 'scroll' ? this.width - (time - comment.time) * this.speed : (this.width - width) / 2,
    }));
  }
}
