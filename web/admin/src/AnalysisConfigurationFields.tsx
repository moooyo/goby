import { useState } from 'react';
import { Accordion, AccordionDetails, AccordionSummary, Box, Stack, TextField, Typography } from './ui';
import { ExpandMoreRounded } from './icons';
import { fieldError } from './formFields';
import { analysisNumberFields, introSkipperFields } from './mediaAnalysis';
import type { AnalysisDraft, AnalysisErrors, AnalysisField } from './mediaAnalysis';

interface Props {
  draft: AnalysisDraft;
  errors: AnalysisErrors;
  mutationError: unknown;
  disabled: boolean;
  onChange: (value: AnalysisDraft) => void;
}

export function AnalysisConfigurationFields({ draft, errors, mutationError, disabled, onChange }: Props) {
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const issue = (field: AnalysisField) => errors[field] ?? fieldError(mutationError, `Profile.${field}`);
  const advancedErrors = introSkipperFields.some((field) => field.advanced && issue(`IntroSkipper.${field.key}`));
  const introFields = (advanced: boolean) => introSkipperFields.filter((field) => Boolean(field.advanced) === advanced).map((field) => {
    const error = issue(`IntroSkipper.${field.key}`);
    return <TextField key={field.key} id={`analysis-intro-${field.key}`} fullWidth label={field.label} value={draft.IntroSkipper[field.key]} disabled={disabled}
      onChange={(event) => { if (field.advanced) setAdvancedOpen(true); onChange({ ...draft, IntroSkipper: { ...draft.IntroSkipper, [field.key]: event.target.value } }); }}
      error={Boolean(error)} helperText={error ?? field.help}
      slotProps={{ htmlInput: { inputMode: field.decimal ? 'decimal' : 'numeric', maxLength: 16, autoComplete: 'off' }, formHelperText: { 'aria-live': 'polite' } }} />;
  });

  return <Stack spacing={3}>
    <Stack component="section" aria-labelledby="analysis-intro-settings-title" spacing={2.5}>
      <Box><Typography component="h3" variant="h4" id="analysis-intro-settings-title">Intro detection</Typography>
        <Typography variant="body2" color="text.secondary" style={{ marginTop: 6 }}>Uses Intro Skipper audio matching. The default values follow upstream. Library settings control which TV libraries are analyzed.</Typography></Box>
      <Box className="goby-grid-sm-2" style={{ gap: 20 }}>{introFields(false)}</Box>
      <Accordion expanded={advancedOpen || advancedErrors} onChange={(_, expanded) => setAdvancedOpen(expanded)} disableGutters elevation={0}
        style={{ backgroundColor: 'transparent', border: '1px solid var(--line)', borderRadius: '12px' }}>
        <AccordionSummary expandIcon={<ExpandMoreRounded />} id="analysis-intro-advanced-heading" aria-controls="analysis-intro-advanced-content">
          <Typography variant="body2" style={{ fontWeight: 600 }}>Advanced audio matching{advancedErrors ? ' · Check values' : ''}</Typography>
        </AccordionSummary>
        <AccordionDetails><Stack spacing={2.5}>
          <Typography variant="body2" color="text.secondary">These upstream controls change how fingerprints match. The ranges shown are Goby's supported processing limits.</Typography>
          <Box className="goby-grid-sm-2" style={{ gap: 20 }}>{introFields(true)}</Box>
        </Stack></AccordionDetails>
      </Accordion>
    </Stack>
    <Stack component="section" aria-labelledby="analysis-processing-settings-title" spacing={2.5}>
      <Box><Typography component="h3" variant="h4" id="analysis-processing-settings-title">Seek previews and processing limits</Typography>
        <Typography variant="body2" color="text.secondary" style={{ marginTop: 6 }}>Preview settings and resource budgets apply to newly admitted work.</Typography></Box>
      <Box className="goby-grid-sm-2" style={{ gap: 20 }}>{analysisNumberFields.map((field) => {
        const error = issue(field.key);
        return <TextField key={field.key} id={`analysis-${field.key}`} fullWidth label={field.label} value={draft[field.key]} disabled={disabled}
          onChange={(event) => onChange({ ...draft, [field.key]: event.target.value })} error={Boolean(error)} helperText={error ?? field.help}
          slotProps={{ htmlInput: { inputMode: 'numeric', maxLength: 16, autoComplete: 'off' }, formHelperText: { 'aria-live': 'polite' } }} />;
      })}</Box>
    </Stack>
  </Stack>;
}
