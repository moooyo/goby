import { mediaAnalysisApi } from './mediaAnalysisApi';
import type { AnalysisRunInput, AnalysisRunReceipt } from './mediaAnalysis';
import { useAdmissionRequest } from './useAdmissionRequest';

const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

export function useCreditsAnalysisRequest(currentUserId: string, itemId: string) {
  const { pending, receipt, busy, error, notice, submit } = useAdmissionRequest<AnalysisRunInput, AnalysisRunReceipt>({
    storageKey: `goby.credits-analysis.admission.${encodeURIComponent(currentUserId)}.${encodeURIComponent(itemId)}`,
    isValidStored: (value): value is AnalysisRunInput => {
      const candidate = value as AnalysisRunInput | null;
      return candidate?.Kind === 'credits' && typeof candidate.RequestId === 'string' && uuidV4.test(candidate.RequestId)
        && typeof candidate.Force === 'boolean' && Array.isArray(candidate.LibraryIds) && candidate.LibraryIds.length === 0
        && Array.isArray(candidate.ItemIds) && candidate.ItemIds.length === 1 && candidate.ItemIds[0] === itemId;
    },
    send: (input, options) => mediaAnalysisApi.start(input, options),
    formatNotice: (value) => value.Admitted
      ? '片尾识别任务已提交，人工标记不会被覆盖。'
      : '已找到本次片尾识别请求的任务记录。',
  });
  return {
    pending, receipt, busy, error, notice,
    start: (force: boolean) => pending ? Promise.resolve() : submit({ Kind: 'credits', RequestId: crypto.randomUUID(), LibraryIds: [], ItemIds: [itemId], Force: force }).then(() => undefined),
    retry: () => pending ? submit(pending).then(() => undefined) : Promise.resolve(),
  };
}
