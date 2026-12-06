import { audioWaveformApi } from './audioWaveformApi';
import { validAudioWaveformRunInput } from './audioWaveform';
import type { AudioWaveformRunInput, AudioWaveformRunReceipt } from './audioWaveform';
import { useAdmissionRequest } from './useAdmissionRequest';

export function useAudioWaveformRequest(currentUserId: string, itemId?: string) {
  const { pending, receipt, busy, error, notice, submit } = useAdmissionRequest<AudioWaveformRunInput, AudioWaveformRunReceipt>({
    storageKey: `goby.audio-waveform.admission.${encodeURIComponent(currentUserId)}.${itemId ? `item.${encodeURIComponent(itemId)}` : 'libraries'}`,
    isValidStored: (value): value is AudioWaveformRunInput =>
      validAudioWaveformRunInput(value) && (itemId
        ? value.ItemIds.length === 1 && value.ItemIds[0] === itemId && value.LibraryIds.length === 0
        : !value.Force && value.ItemIds.length === 0 && value.LibraryIds.length === 1),
    send: (input, options) => audioWaveformApi.start(input, options),
    formatNotice: (value) => value.Admitted
      ? `波形生成请求已提交，新增 ${value.Queued} 个待处理条目。`
      : '已找到这次波形生成请求的处理记录。',
  });
  return {
    pending, receipt, busy, error, notice,
    start: (selection: Pick<AudioWaveformRunInput, 'LibraryIds' | 'ItemIds' | 'Force'>) => pending ? Promise.resolve(false) : submit({ ...selection, Kind: 'waveform', RequestId: crypto.randomUUID() }),
    retry: () => pending ? submit(pending) : Promise.resolve(false),
  };
}
