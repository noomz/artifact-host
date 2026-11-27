package sites

import (
	"context"
	"errors"
	"log"

	"github.com/noomz/artifact-host/internal/domain"
)

// ParseDefaultQuota reads ARTIFACT_HOST_DEFAULT_QUOTA. Empty means no limit.
func ParseDefaultQuota(s string) (*int64, error) {
	if s == "" {
		return nil, nil
	}
	n, err := domain.ParseByteSize(s)
	if err != nil {
		return nil, errors.New("ARTIFACT_HOST_DEFAULT_QUOTA=" + err.Error())
	}
	return &n, nil
}

// Quotas reports the quota of actor and each of its teams. Admin gets every
// user's and team's.
func (h *Host) Quotas(ctx context.Context, actor domain.Principal) ([]domain.Quota, error) {
	if actor.Admin {
		return h.AllQuotas(ctx)
	}
	if actor.User == "" {
		return nil, domain.ErrUnauthorized
	}
	owners := []domain.ProjectOwner{domain.UserOwner(actor.User)}
	for _, t := range actor.Teams {
		owners = append(owners, domain.TeamOwner(t))
	}
	return h.Meta.Quotas(ctx, owners, h.DefaultQuota)
}

// AllQuotas reports every user's quota, then every team's.
func (h *Host) AllQuotas(ctx context.Context) ([]domain.Quota, error) {
	users, err := h.Meta.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	teams, err := h.Meta.ListTeams(ctx)
	if err != nil {
		return nil, err
	}
	owners := make([]domain.ProjectOwner, 0, len(users)+len(teams))
	for _, u := range users {
		owners = append(owners, domain.UserOwner(u.ID))
	}
	for _, t := range teams {
		owners = append(owners, domain.TeamOwner(t.ID))
	}
	return h.Meta.Quotas(ctx, owners, h.DefaultQuota)
}

// SetQuota sets an owner's limit, or with nil returns it to the default.
// Only admin may.
func (h *Host) SetQuota(ctx context.Context, actor domain.Principal, owner domain.ProjectOwner, limit *int64) (domain.Quota, error) {
	if !actor.Admin {
		return domain.Quota{}, domain.ErrForbidden
	}
	if err := h.Meta.SetQuota(ctx, owner, limit); err != nil {
		return domain.Quota{}, err
	}
	qs, err := h.Meta.Quotas(ctx, []domain.ProjectOwner{owner}, h.DefaultQuota)
	if err != nil {
		return domain.Quota{}, err
	}
	return qs[0], nil
}

// forgetRefused removes a new artifact whose first version the quota
// refused. It has no version and no file in S3, and no caller has its id.
func (h *Host) forgetRefused(ctx context.Context, site domain.SiteID, err error) {
	var qe *domain.QuotaError
	if !errors.As(err, &qe) {
		return
	}
	if err := h.Meta.DeleteSite(context.WithoutCancel(ctx), site); err != nil {
		log.Printf("remove refused artifact %s: %v", site, err)
	}
}
