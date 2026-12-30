// Root barrel for @goby/shared (strictly protocol-neutral; adminV1Types stays on its own subpath).

export * from './format.ts';
export * from './hashRouter.ts';
export * from './httpClient.ts';
export * from './nativeSdk.ts';
export * from './passkey.ts';
export * from './queryCache.ts';
export * from './realtimeEvents.ts';
export { ConfirmDialog, type ConfirmDialogProps, type ConfirmDialogSpec } from './ConfirmDialog.tsx';
export { ErrorBoundary, type ErrorBoundaryProps } from './ErrorBoundary.tsx';
export { useModalFocusTrap, type ModalFocusTrapOptions } from './modalFocusTrap.ts';
