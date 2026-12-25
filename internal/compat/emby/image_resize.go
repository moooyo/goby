package emby

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/mediaplane"
)

type queryIntCandidate struct {
	raw   string
	set   bool
	exact bool
}

func (c *queryIntCandidate) record(val string, exact bool) {
	if val == "" {
		return
	}
	if exact {
		if !c.exact {
			c.raw, c.set, c.exact = val, true, true
		}
		return
	}
	if !c.set {
		c.raw, c.set = val, true
	}
}

func (c queryIntCandidate) parse() int {
	if !c.set {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(c.raw))
	if err != nil {
		return 0
	}
	return v
}

func parseImageRequest(r *http.Request, blobKey string) mediaplane.ImageRequest {
	req := mediaplane.ImageRequest{BlobKey: blobKey}
	rest := r.URL.RawQuery
	if rest == "" {
		return req
	}

	var maxW, maxH, width, height, quality queryIntCandidate
	hasFormat := false
	hasExactFormat := false

	for len(rest) > 0 {
		seg := rest
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			seg = rest[:amp]
			rest = rest[amp+1:]
		} else {
			rest = ""
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		k, ok := unescapeQueryComponent(seg[:eq])
		if !ok {
			continue
		}
		var target *queryIntCandidate
		exact := false
		switch len(k) {
		case 5:
			if k == "width" {
				target, exact = &width, true
			} else if strings.EqualFold(k, "width") {
				target = &width
			}
		case 6:
			if strings.EqualFold(k, "format") {
				exactFmt := k == "format"
				if !hasFormat || (exactFmt && !hasExactFormat) {
					if v, ok := unescapeQueryComponent(seg[eq+1:]); ok && v != "" {
						req.Format = v
						hasFormat = true
						if exactFmt {
							hasExactFormat = true
						}
					}
				}
				continue
			}
			if k == "height" {
				target, exact = &height, true
			} else if strings.EqualFold(k, "height") {
				target = &height
			}
		case 7:
			if k == "quality" {
				target, exact = &quality, true
			} else if strings.EqualFold(k, "quality") {
				target = &quality
			}
		case 8:
			if k == "maxWidth" {
				target, exact = &maxW, true
			} else if strings.EqualFold(k, "maxWidth") {
				target = &maxW
			}
		case 9:
			if k == "maxHeight" {
				target, exact = &maxH, true
			} else if strings.EqualFold(k, "maxHeight") {
				target = &maxH
			}
		}
		if target == nil {
			continue
		}
		if v, ok := unescapeQueryComponent(seg[eq+1:]); ok {
			target.record(v, exact)
		}
	}

	mw := max(maxW.parse(), 0)
	mh := max(maxH.parse(), 0)
	if w := width.parse(); w > 0 && (mw == 0 || w < mw) {
		mw = w
	}
	if h := height.parse(); h > 0 && (mh == 0 || h < mh) {
		mh = h
	}
	req.MaxWidth = mw
	req.MaxHeight = mh
	req.Quality = max(quality.parse(), 0)
	return req
}
