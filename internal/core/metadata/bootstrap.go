package metadata

import (
	"fmt"
	"strings"
)

// DefaultRegistryConfig configures built-in scrapers (such as TMDB) and
// out-of-process HTTP metadata providers registered at node startup.
type DefaultRegistryConfig struct {
	TMDBAPIKey        string
	TMDBLanguage      string
	TMDBBaseURL       string
	TMDBImageBaseURL  string
	MetadataProviders string
}

// ProviderRegistry holds pre-constructed metadata scrapers and external HTTP
// providers ready to attach to a metadata.Service.
type ProviderRegistry struct {
	Scrapers  []Scraper
	Providers []MetadataProvider
}

// NewDefaultRegistry parses and constructs the configured built-in scrapers and
// external HTTP metadata providers.
func NewDefaultRegistry(cfg DefaultRegistryConfig) (*ProviderRegistry, error) {
	reg := &ProviderRegistry{}

	if strings.TrimSpace(cfg.TMDBAPIKey) != "" {
		tmdbScraper, err := NewTMDBScraper(TMDBConfig{
			APIKey:       cfg.TMDBAPIKey,
			Language:     cfg.TMDBLanguage,
			BaseURL:      cfg.TMDBBaseURL,
			ImageBaseURL: cfg.TMDBImageBaseURL,
		})
		if err != nil {
			return nil, fmt.Errorf("init tmdb scraper: %w", err)
		}
		reg.Scrapers = append(reg.Scrapers, tmdbScraper)
	}

	if strings.TrimSpace(cfg.MetadataProviders) != "" {
		providerSpecs, err := ParseProviderSpecs(cfg.MetadataProviders)
		if err != nil {
			return nil, fmt.Errorf("parse metadata providers: %w", err)
		}
		for _, spec := range providerSpecs {
			hp, err := NewHTTPProvider(spec)
			if err != nil {
				return nil, fmt.Errorf("init metadata provider %q: %w", spec.Name, err)
			}
			reg.Providers = append(reg.Providers, hp)
		}
	}

	return reg, nil
}

// Register attaches all configured scrapers and providers to svc.
func (r *ProviderRegistry) Register(svc *Service) error {
	if r == nil || svc == nil {
		return nil
	}
	for _, sc := range r.Scrapers {
		if err := svc.RegisterScraper(sc); err != nil {
			return fmt.Errorf("register metadata scraper %q: %w", sc.Name(), err)
		}
	}
	for _, p := range r.Providers {
		if err := svc.RegisterProvider(p); err != nil {
			return fmt.Errorf("register metadata provider %q: %w", p.Name(), err)
		}
	}
	return nil
}
