import type { ReactNode } from 'react';
import { Box, Chip, Stack, Typography } from './ui';
import type { ChipProps } from './ui';
import { useTranslation } from './i18n';
import './access-pages.css';

const tones = {
  success: { background: 'color-mix(in srgb, var(--ok) 10%, transparent)', foreground: 'var(--ok)' },
  warning: { background: 'color-mix(in srgb, var(--warn) 10%, transparent)', foreground: 'var(--warn)' },
  error: { background: 'color-mix(in srgb, var(--err) 10%, transparent)', foreground: 'var(--err)' },
  info: { background: 'var(--acc-soft)', foreground: 'var(--acc-ink)' },
  neutral: { background: 'var(--s3)', foreground: 'var(--ink2)' },
};

export function AccessBadge({ tone = 'neutral', ...props }: Omit<ChipProps, 'color'> & { tone?: keyof typeof tones }) {
  const color = tones[tone];
  return <Chip {...props} size="small" style={{ height: 24, borderRadius: '999px', border: '1px solid var(--line)', backgroundColor: color.background, color: color.foreground, fontSize: 11, fontWeight: 600, ...props.style }} />;
}

export function AccessIconTile({ children }: { children: ReactNode }) {
  return <Box style={{ width: 32, height: 32, borderRadius: '9px', display: 'grid', placeItems: 'center', flexShrink: 0, backgroundColor: 'var(--s3)', color: 'var(--ink2)' }}>{children}</Box>;
}

export function AccessTableHeader({ title, count, children }: { title: string; count?: number; children: ReactNode }) {
  return <Stack direction={{ xs: 'column', sm: 'row' }} className="goby-align-sm-center" style={{ justifyContent: 'space-between', flexWrap: 'wrap', gap: 12, paddingLeft: 16, paddingRight: 16, paddingTop: 10, paddingBottom: 10, minHeight: 44 }}>
    <Stack direction="row" style={{ alignItems: 'center', gap: 8, flexShrink: 0 }}><Typography variant="h4" component="h2">{title}</Typography>{count !== undefined && <AccessBadge label={new Intl.NumberFormat(typeof document === 'undefined' ? 'en-US' : document.documentElement.lang).format(count)} />}</Stack>
    {children}
  </Stack>;
}

export function AccessDetails({ children, label = 'More details' }: { children: ReactNode; label?: string }) {
  const { t } = useTranslation();
  return <Box component="details" style={{ marginTop: 4, color: 'var(--ink2)', fontSize: 11 }}>
    <summary>{t(label)}</summary>
    <Box style={{ marginTop: 6 }}>{children}</Box>
  </Box>;
}
