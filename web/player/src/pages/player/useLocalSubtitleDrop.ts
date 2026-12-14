import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type DragEvent,
  type MutableRefObject,
  type SetStateAction,
} from 'react';
import {
  detectLocalSubtitleExtension,
  parseLocalSubtitleBytes,
  validateLocalSubtitleFile,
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
  const ownedObjectUrlRef = useRef<string | null>(null);

  const revokeOwnedObjectUrl = useCallback(() => {
    if (ownedObjectUrlRef.current) {
      URL.revokeObjectURL(ownedObjectUrlRef.current);
      ownedObjectUrlRef.current = null;
    }
  }, []);

  useEffect(() => {
    return () => {
      revokeOwnedObjectUrl();
    };
  }, [revokeOwnedObjectUrl]);

  const setLocalSubtitleSafe = useCallback(
    (action: SetStateAction<LocalSubtitleTrack | null>) => {
      setLocalSubtitle((prev) => {
        const next = typeof action === 'function' ? action(prev) : action;
        if (!next || next.objectUrl !== ownedObjectUrlRef.current) {
          revokeOwnedObjectUrl();
        }
        ownedObjectUrlRef.current = next?.objectUrl ?? null;
        return next;
      });
    },
    [revokeOwnedObjectUrl],
  );

  const loadLocalSubtitleFile = useCallback(
    async (file: File) => {
      try {
        // Validate extension and size BEFORE reading bytes into RAM.
        const ext = validateLocalSubtitleFile(file.name, file.size);
        if (ext === '.sup') {
          const objectUrl = URL.createObjectURL(file);
          const label = file.name.replace(/\.[^.]+$/, '') || file.name;
          const parsed: LocalSubtitleTrack = {
            id: `local:${file.name}:${Date.now()}`,
            filename: file.name,
            label,
            codec: 'pgs',
            content: '',
            objectUrl,
          };
          setLocalSubtitleSafe(parsed);
          flashHudRef.current(`Local PGS: ${parsed.label}`, 'subtitles');
          onNotify(`Loaded local PGS subtitle: ${parsed.filename}`);
          return;
        }
        const buf = await file.arrayBuffer();
        const parsed = parseLocalSubtitleBytes(file.name, new Uint8Array(buf));
        setLocalSubtitleSafe(parsed);
        flashHudRef.current(`Local Sub: ${parsed.label}`, 'subtitles');
        const encSuffix =
          parsed.encoding && parsed.encoding !== 'utf-8'
            ? ` (${parsed.encoding.toUpperCase()})`
            : '';
        onNotify(`Loaded local subtitle: ${parsed.filename}${encSuffix}`);
      } catch (err) {
        onNotify(err instanceof Error ? err.message : 'Unable to load subtitle file.');
      }
    },
    [flashHudRef, onNotify, setLocalSubtitleSafe],
  );

  const clearLocalSubtitle = useCallback(() => {
    setLocalSubtitleSafe(null);
    flashHudRef.current('Local subtitle cleared', 'subtitles');
  }, [flashHudRef, setLocalSubtitleSafe]);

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
    setLocalSubtitle: setLocalSubtitleSafe,
    isDraggingSubtitle,
    localSubInputRef,
    loadLocalSubtitleFile,
    clearLocalSubtitle,
    pickLocalSubtitle,
    dragHandlers,
  };
}
