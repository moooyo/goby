import { useCallback, useRef, useState, type DragEvent, type MutableRefObject } from 'react';
import {
  detectLocalSubtitleExtension,
  parseLocalSubtitleText,
  type LocalSubtitleTrack,
} from '../../lib/subtitles/localSubtitle.ts';
import type { IconName } from '../../components/Icons';

export interface UseLocalSubtitleDropOptions {
  flashHudRef: MutableRefObject<(label: string, icon?: IconName) => void>;
  onNotify: (message: string) => void;
}

export function useLocalSubtitleDrop({ flashHudRef, onNotify }: UseLocalSubtitleDropOptions) {
  const [localSubtitle, setLocalSubtitle] = useState<LocalSubtitleTrack | null>(null);
  const [isDraggingSubtitle, setIsDraggingSubtitle] = useState(false);
  const dragDepthRef = useRef(0);
  const localSubInputRef = useRef<HTMLInputElement | null>(null);

  const loadLocalSubtitleFile = useCallback(
    async (file: File) => {
      try {
        const text = await file.text();
        const parsed = parseLocalSubtitleText(file.name, text, file.size);
        setLocalSubtitle(parsed);
        flashHudRef.current(`Local Sub: ${parsed.label}`, 'subtitles');
        onNotify(`Loaded local subtitle: ${parsed.filename}`);
      } catch (err) {
        onNotify(err instanceof Error ? err.message : 'Unable to load subtitle file.');
      }
    },
    [flashHudRef, onNotify],
  );

  const clearLocalSubtitle = useCallback(() => {
    setLocalSubtitle(null);
    flashHudRef.current('Local subtitle cleared', 'subtitles');
  }, [flashHudRef]);

  const pickLocalSubtitle = useCallback(() => {
    localSubInputRef.current?.click();
  }, []);

  const dragHandlers = {
    onDragEnter: (e: DragEvent<HTMLDivElement>) => {
      if (!e.dataTransfer?.types?.includes('Files')) return;
      e.preventDefault();
      dragDepthRef.current += 1;
      setIsDraggingSubtitle(true);
    },
    onDragOver: (e: DragEvent<HTMLDivElement>) => {
      if (!e.dataTransfer?.types?.includes('Files')) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = 'copy';
    },
    onDragLeave: (e: DragEvent<HTMLDivElement>) => {
      if (!e.dataTransfer?.types?.includes('Files')) return;
      e.preventDefault();
      dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
      if (dragDepthRef.current === 0) {
        setIsDraggingSubtitle(false);
      }
    },
    onDrop: (e: DragEvent<HTMLDivElement>) => {
      if (!e.dataTransfer?.files?.length) return;
      e.preventDefault();
      dragDepthRef.current = 0;
      setIsDraggingSubtitle(false);
      const files = Array.from(e.dataTransfer.files);
      const subFile = files.find((f) => detectLocalSubtitleExtension(f.name) !== null) ?? files[0];
      if (subFile) {
        void loadLocalSubtitleFile(subFile);
      }
    },
  };

  return {
    localSubtitle,
    setLocalSubtitle,
    isDraggingSubtitle,
    localSubInputRef,
    loadLocalSubtitleFile,
    clearLocalSubtitle,
    pickLocalSubtitle,
    dragHandlers,
  };
}
