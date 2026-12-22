package db

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

func CanonicalPropertyDomain(ctx context.Context, domain string) (string, bool) {
	if domain == "" {
		return "", true
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	ascii = strings.TrimSuffix(ascii, ".")
	if err != nil {
		slog.WarnContext(ctx, "Failed to normalize property domain", "domain", domain, common.ErrAttr(err))
		return domain, false
	}
	if ascii == "" || strings.HasPrefix(ascii, ".") || strings.HasSuffix(ascii, ".") || strings.Contains(ascii, "..") {
		return ascii, false
	}
	return ascii, true
}

// Lowercasing Unicode before IDNA can change the hostname (for example, U+0130).
func PropertyDomainForStorage(domain string) string {
	domain = strings.TrimSuffix(domain, ".")
	if utf8.RuneCountInString(domain) == len(domain) {
		return strings.ToLower(domain)
	}
	return domain
}

func propertyDomainOverride(ctx context.Context, domain string) pgtype.Text {
	ascii, ok := CanonicalPropertyDomain(ctx, domain)
	if !ok {
		return pgtype.Text{}
	}
	if ascii == domain {
		return Text("")
	}
	return Text(ascii)
}

// Keep origin checks working for properties awaiting the on-demand backfill.
func normalizePropertyDomain(ctx context.Context, property *dbgen.Property) {
	if property != nil && !property.DomainASCII.Valid {
		property.DomainASCII = propertyDomainOverride(ctx, property.Domain)
	}
}

// BackfillPropertyDomains processes at most limit batches. A zero limit runs until no rows remain.
func (impl *BusinessStoreImpl) BackfillPropertyDomains(ctx context.Context, batchSize, limit int32) error {
	if batchSize <= 0 || limit < 0 {
		return ErrInvalidInput
	}
	if impl.querier == nil {
		return ErrMaintenance
	}

	query := &dbgen.GetPropertyDomainsToNormalizeParams{BatchSize: batchSize}
	var total, skipped int64
	for i := int32(0); limit == 0 || i < limit; i++ {
		batch, err := impl.querier.GetPropertyDomainsToNormalize(ctx, query)
		if err != nil {
			return err
		}
		if batch.BatchCount == 0 {
			slog.InfoContext(ctx, "Property domain backfill complete", "processed", total, "skipped", skipped)
			return nil
		}
		updates := &dbgen.BackfillPropertyDomainsParams{
			Ids:     batch.Ids[:0],
			Domains: batch.Domains[:0],
		}
		for i, domain := range batch.Domains {
			ascii := propertyDomainOverride(ctx, domain)
			if !ascii.Valid {
				skipped++
				continue
			}
			updates.Ids = append(updates.Ids, batch.Ids[i])
			updates.Domains = append(updates.Domains, ascii.String)
		}
		if len(updates.Ids) > 0 {
			if err := impl.querier.BackfillPropertyDomains(ctx, updates); err != nil {
				return err
			}
		}
		query.AfterID = batch.LastID
		total += batch.BatchCount
		slog.DebugContext(ctx, "Backfilled property domains", "lastID", batch.LastID, "processed", total)
	}
	slog.InfoContext(ctx, "Property domain backfill reached batch limit", "limit", limit, "processed", total, "skipped", skipped)
	return nil
}

// ConfigureServiceDomains is called at startup with the hosts of the API, portal and CDN.
func (s *BusinessStore) ConfigureServiceDomains(ctx context.Context, hosts ...string) {
	var roots []string
	for _, host := range hosts {
		if host == "" || common.IsIPAddress(host) {
			continue
		}
		domain, _ := CanonicalPropertyDomain(ctx, host)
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
