package db

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

func canonicalPropertyDomain(ctx context.Context, domain string) string {
	if domain == "" {
		return ""
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	ascii = strings.TrimSuffix(ascii, ".")
	if err != nil || ascii == "" {
		slog.WarnContext(ctx, "Failed to normalize property domain", "domain", domain, common.ErrAttr(err))
		// Preserve the origin check's fallback for invalid legacy domains.
		return domain
	}
	return ascii
}

// Keep origin checks working for properties awaiting the on-demand backfill.
func normalizePropertyDomain(ctx context.Context, property *dbgen.Property) {
	if property != nil && property.DomainASCII == "" && property.Domain != "" {
		property.DomainASCII = canonicalPropertyDomain(ctx, property.Domain)
	}
}

func (impl *BusinessStoreImpl) BackfillPropertyDomains(ctx context.Context) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	var lastID int32
	total := 0
	for {
		rows, err := impl.querier.GetPropertyDomainsToNormalize(ctx, lastID)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			slog.InfoContext(ctx, "Property domain backfill complete", "processed", total)
			return nil
		}
		params := &dbgen.BackfillPropertyDomainsParams{
			Ids:     make([]int32, len(rows)),
			Domains: make([]string, len(rows)),
		}
		for i, row := range rows {
			params.Ids[i] = row.ID
			params.Domains[i] = canonicalPropertyDomain(ctx, row.Domain)
		}
		if err := impl.querier.BackfillPropertyDomains(ctx, params); err != nil {
			return err
		}
		lastID = rows[len(rows)-1].ID
		total += len(rows)
		slog.DebugContext(ctx, "Backfilled property domains", "lastID", lastID, "processed", total)
	}
}

// ConfigureServiceDomains is called at startup with the hosts of the API, portal and CDN.
func (s *BusinessStore) ConfigureServiceDomains(ctx context.Context, hosts ...string) {
	var roots []string
	for _, host := range hosts {
		if host == "" || common.IsIPAddress(host) {
			continue
		}
		domain := canonicalPropertyDomain(ctx, host)
		if root, err := publicsuffix.EffectiveTLDPlusOne(domain); err == nil {
			domain = root
		}
		if domain != "" && !slices.Contains(roots, domain) {
			roots = append(roots, domain)
		}
	}
	s.defaultImpl.serviceDomains = roots
}

func (impl *BusinessStoreImpl) isServiceDomain(domain string) bool {
	for _, root := range impl.serviceDomains {
		if common.IsSubDomainOrDomain(domain, root) {
			return true
		}
	}
	return false
}

// Stop at the registrable domain so a shared suffix cannot claim other tenants.
func propertyParentDomains(domain string) []string {
	root, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		return nil
	}
	var parents []string
	for domain != root {
		_, domain, _ = strings.Cut(domain, ".")
		parents = append(parents, domain)
	}
	return parents
}
