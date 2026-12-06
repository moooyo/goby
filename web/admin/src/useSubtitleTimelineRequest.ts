import { subtitleTimelineApi } from './subtitleTimelineApi';
import { validSubtitleTimelineRunInput } from './subtitleTimeline';
import type { SubtitleTimelineRunInput, SubtitleTimelineRunReceipt } from './subtitleTimeline';
import { useAdmissionRequest } from './useAdmissionRequest';

export function useSubtitleTimelineRequest(currentUserId: string, itemId?: string) {
  const { pending, receipt, busy, error, notice, submit } = useAdmissionRequest<SubtitleTimelineRunInput, SubtitleTimelineRunReceipt>({
    storageKey: `goby.subtitle-timeline.admission.${encodeURIComponent(currentUserId)}.${itemId ? `item.${encodeURIComponent(itemId)}` : 'libraries'}`,
    isValidStored: (value): value is SubtitleTimelineRunInput =>
      validSubtitleTimelineRunInput(value) && (itemId
        ? value.ItemIds.length === 1 && value.ItemIds[0] === itemId && value.LibraryIds.length === 0
        : value.ItemIds.length === 0 && value.LibraryIds.length === 1),
    send: (input, options) => subtitleTimelineApi.start(input, options),
    formatNotice: (value) => value.Admitted
      ? `时间轴生成请求已提交，新增 ${value.Queued} 个待处理条目。`
      : '已找到这次时间轴生成请求的处理记录。',
  });
  return {
    pending, receipt, busy, error, notice,
    start: (selection: Pick<SubtitleTimelineRunInput, 'LibraryIds' | 'ItemIds' | 'Force'>) => pending ? Promise.resolve(false) : submit({ ...selection, Kind: 'subtitle-timeline', RequestId: crypto.randomUUID() }),
    retry: () => pending ? submit(pending) : Promise.resolve(false),
  };
}
