const SAMPLE_SIZE = 24;
const HUE_SLOTS = 24;

function hueOf(red: number, green: number, blue: number, max: number, chroma: number) {
  const sector = max === red ? (green - blue) / chroma : max === green ? 2 + (blue - red) / chroma : 4 + (red - green) / chroma;
  return (sector * 60 + 360) % 360;
}

// Keep derived accents light enough for dark surfaces and dark text on filled pills.
function luminance(hue: number, saturation: number, lightness: number) {
  const linear = (x: number) => x <= 0.04045 ? x / 12.92 : ((x + 0.055) / 1.055) ** 2.4;
  const a = saturation * Math.min(lightness, 1 - lightness);
  function channel(n: number) {
    const k = (n + hue / 30) % 12;
    return linear(lightness - a * Math.max(-1, Math.min(k - 3, 9 - k, 1)));
  }
  return 0.2126 * channel(0) + 0.7152 * channel(8) + 0.0722 * channel(4);
}

export function artworkAccentFromPixels(pixels: Uint8ClampedArray): string | undefined {
  const bins = Array.from({ length: HUE_SLOTS }, () => ({ weight: 0, red: 0, green: 0, blue: 0 }));
  let eligibleWeight = 0;
  for (let index = 0; index + 3 < pixels.length; index += 4) {
    if (pixels[index + 3] < 128) continue;
    const red = pixels[index] / 255, green = pixels[index + 1] / 255, blue = pixels[index + 2] / 255;
    const max = Math.max(red, green, blue), min = Math.min(red, green, blue);
    const chroma = max - min, lightness = (max + min) / 2;
    if (chroma < 0.1 || lightness < 0.1 || lightness > 0.92) continue;
    const hue = hueOf(red, green, blue, max, chroma);
    const weight = chroma ** 2 * (1 - Math.abs(lightness - 0.5));
    const bin = bins[Math.floor(hue / (360 / HUE_SLOTS))];
    bin.weight += weight;
    bin.red += red * weight;
    bin.green += green * weight;
    bin.blue += blue * weight;
    eligibleWeight += weight;
  }
  if (eligibleWeight < pixels.length / 4 * 0.008) return;
  const dominant = bins.reduce((best, bin) => bin.weight > best.weight ? bin : best);
  if (!dominant.weight) return;
  const red = dominant.red / dominant.weight, green = dominant.green / dominant.weight, blue = dominant.blue / dominant.weight;
  const max = Math.max(red, green, blue), min = Math.min(red, green, blue), chroma = max - min;
  const hue = Math.round(hueOf(red, green, blue, max, chroma));
  const saturation = Math.round(100 * Math.min(0.7, Math.max(0.38, chroma / (1 - Math.abs(max + min - 1)))));
  let lightness = 66;
  while (luminance(hue, saturation / 100, lightness / 100) < 0.31) lightness += 2;
  return `hsl(${hue} ${saturation}% ${lightness}%)`;
}

// Sample the image already displayed by the caller. Never issue another artwork request.
export function readArtworkAccent(image: HTMLImageElement): string | undefined {
  if (!image.complete || !image.naturalWidth) return;
  try {
    const canvas = document.createElement('canvas');
    canvas.width = canvas.height = SAMPLE_SIZE;
    const context = canvas.getContext('2d');
    if (!context) return;
    context.drawImage(image, 0, 0, SAMPLE_SIZE, SAMPLE_SIZE);
    return artworkAccentFromPixels(context.getImageData(0, 0, SAMPLE_SIZE, SAMPLE_SIZE).data);
  } catch {
    // An unreadable image leaves the design's original amber accent intact.
  }
}
