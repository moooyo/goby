const MAX_INT64_DECIMAL = '9223372036854775807';

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function hasOnlyFields(value: Record<string, unknown>, allowed: readonly string[]): boolean {
  return Object.keys(value).every((key) => allowed.includes(key));
}

export function isNonNegativeInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

export function isPositiveInt64Decimal(value: unknown): value is string {
  return typeof value === 'string' && /^[1-9][0-9]*$/.test(value)
    && (value.length < MAX_INT64_DECIMAL.length
      || (value.length === MAX_INT64_DECIMAL.length && value <= MAX_INT64_DECIMAL));
}

export function isTimestamp(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && Number.isFinite(Date.parse(value));
}
