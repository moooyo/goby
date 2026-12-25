package collections

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Repository defines persistence operations for protocol-neutral collections,
// ordered entries, and per-user shares.
type Repository interface {
	Create(ctx context.Context, col Collection, itemIDs []int64) (Collection, error)
	GetDetail(ctx context.Context, collectionID int64) (CollectionDetail, error)
	ListAccessible(ctx context.Context, actor Actor, filter ListFilter) ([]Collection, int, error)
	Update(ctx context.Context, col Collection) (Collection, error)
	Delete(ctx context.Context, collectionID int64) error
	AddItems(ctx context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error)
	RemoveItems(ctx context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error)
	ReorderItems(ctx context.Context, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error)
	SetShare(ctx context.Context, collectionID, targetUserID int64, canEdit bool, now time.Time) error
	RemoveShare(ctx context.Context, collectionID, targetUserID int64, now time.Time) error
}

// Service implements protocol-neutral collection & playlist management with
// strict owner/admin/shared/public ACL enforcement.
type Service struct {
	repo Repository
	now  func() time.Time
}

// NewService constructs a Service backed by repo.
func NewService(repo Repository) *Service {
	return &Service{
		repo: repo,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) ensureRepo() error {
	if s == nil || s.repo == nil {
		return errors.New("collections: nil repository")
	}
	return nil
}

// SetClock overrides the clock used for timestamps (intended for deterministic tests).
func (s *Service) SetClock(fn func() time.Time) {
	if s != nil && fn != nil {
		s.now = fn
	}
}

// Create validates input and creates a new boxset or playlist owned by actor.
func (s *Service) Create(ctx context.Context, actor Actor, input CreateInput) (Collection, error) {
	if err := s.ensureRepo(); err != nil {
		return Collection{}, err
	}
	if actor.UserID <= 0 && !actor.IsAdmin {
		return Collection{}, ErrForbidden
	}
	kind := Kind(strings.ToLower(strings.TrimSpace(string(input.Kind))))
	if !kind.Valid() {
		return Collection{}, ErrInvalidInput
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return Collection{}, ErrInvalidInput
	}
	visibility := Visibility(strings.ToLower(strings.TrimSpace(string(input.Visibility))))
	if visibility == "" {
		visibility = VisibilityPrivate
	}
	if !visibility.Valid() {
		return Collection{}, ErrInvalidInput
	}
	itemIDs, err := dedupPositiveItemIDs(input.ItemIDs)
	if err != nil {
		return Collection{}, err
	}

	now := s.now().UTC()
	col := Collection{
		Kind:          kind,
		OwnerUserID:   actor.UserID,
		Visibility:    visibility,
		Title:         title,
		SortTitle:     normalizeSortTitle(title, input.SortTitle),
		Overview:      strings.TrimSpace(input.Overview),
		PosterBlobKey: strings.TrimSpace(input.PosterBlobKey),
		ItemCount:     len(itemIDs),
		CanEdit:       true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	created, err := s.repo.Create(ctx, col, itemIDs)
	if err != nil {
		return Collection{}, err
	}
	created.CanEdit = true
	return created, nil
}

// Get returns the CollectionDetail if actor has read access.
func (s *Service) Get(ctx context.Context, actor Actor, collectionID int64) (CollectionDetail, error) {
	if err := s.ensureRepo(); err != nil {
		return CollectionDetail{}, err
	}
	if collectionID <= 0 {
		return CollectionDetail{}, ErrInvalidInput
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if !canRead(actor, detail.Collection, detail.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	detail.CanEdit = canEdit(actor, detail.Collection, detail.Shares)
	detail.ItemCount = len(detail.Entries)
	detail.Shares = filterSharesForActor(actor, detail.Collection, detail.Shares)
	if detail.Entries == nil {
		detail.Entries = []Entry{}
	}
	return detail, nil
}

// List returns paginated collections readable by actor matching filter.
func (s *Service) List(ctx context.Context, actor Actor, filter ListFilter) ([]Collection, int, error) {
	if err := s.ensureRepo(); err != nil {
		return nil, 0, err
	}
	if actor.UserID <= 0 && !actor.IsAdmin {
		return nil, 0, ErrForbidden
	}
	if filter.Kind != "" {
		filter.Kind = Kind(strings.ToLower(strings.TrimSpace(string(filter.Kind))))
		if !filter.Kind.Valid() {
			return nil, 0, ErrInvalidInput
		}
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Limit <= 0 {
		filter.Limit = defaultListLimit
	}
	if filter.Limit > maxListLimit {
		filter.Limit = maxListLimit
	}

	cols, total, err := s.repo.ListAccessible(ctx, actor, filter)
	if err != nil {
		return nil, 0, err
	}
	if cols == nil {
		cols = []Collection{}
	}
	return cols, total, nil
}

// transactionalUpdateRepository is an optional Repository extension implemented
// by *PGRepository that locks the collection row FOR UPDATE, verifies actor ACLs
// inside the same transaction, and applies UpdateInput atomically without TOCTOU.
type transactionalUpdateRepository interface {
	UpdateAuthorized(ctx context.Context, actor Actor, collectionID int64, input UpdateInput, now time.Time) (Collection, error)
}

// transactionalMutationRepository extends transactionalUpdateRepository so every
// collection mutator (Delete, AddItems, RemoveItems, ReorderItems, SetShare,
// RemoveShare) enforces canManage/canEdit inside a single FOR UPDATE transaction.
type transactionalMutationRepository interface {
	transactionalUpdateRepository
	DeleteAuthorized(ctx context.Context, actor Actor, collectionID int64) error
	AddItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error)
	RemoveItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error)
	ReorderItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error)
	SetShareAuthorized(ctx context.Context, actor Actor, collectionID, targetUserID int64, allowEdit bool, now time.Time) error
	RemoveShareAuthorized(ctx context.Context, actor Actor, collectionID, targetUserID int64, now time.Time) error
}

func finalizeEditableDetail(actor Actor, detail CollectionDetail) CollectionDetail {
	detail.CanEdit = true
	detail.ItemCount = len(detail.Entries)
	detail.Shares = filterSharesForActor(actor, detail.Collection, detail.Shares)
	if detail.Entries == nil {
		detail.Entries = []Entry{}
	}
	return detail
}

func applyCollectionUpdate(actor Actor, col Collection, shares []Share, input UpdateInput, now time.Time) (Collection, error) {
	if !canEdit(actor, col, shares) {
		return Collection{}, ErrForbidden
	}
	if input.Visibility != nil {
		if !canManage(actor, col) {
			return Collection{}, ErrForbidden
		}
		vis := Visibility(strings.ToLower(strings.TrimSpace(string(*input.Visibility))))
		if !vis.Valid() {
			return Collection{}, ErrInvalidInput
		}
		col.Visibility = vis
	}
	if input.Title != nil {
		title := strings.TrimSpace(*input.Title)
		if title == "" {
			return Collection{}, ErrInvalidInput
		}
		oldDefault := normalizeSortTitle(col.Title, "")
		col.Title = title
		if input.SortTitle == nil && (col.SortTitle == "" || strings.EqualFold(strings.TrimSpace(col.SortTitle), oldDefault)) {
			col.SortTitle = normalizeSortTitle(title, "")
		}
	}
	if input.SortTitle != nil {
		col.SortTitle = normalizeSortTitle(col.Title, *input.SortTitle)
	}
	if input.Overview != nil {
		col.Overview = strings.TrimSpace(*input.Overview)
	}
	if input.PosterBlobKey != nil {
		col.PosterBlobKey = strings.TrimSpace(*input.PosterBlobKey)
	}
	col.UpdatedAt = now.UTC()
	return col, nil
}

// Update modifies mutable metadata on a collection. Requires edit access;
// changing visibility additionally requires owner or admin privileges.
func (s *Service) Update(ctx context.Context, actor Actor, collectionID int64, input UpdateInput) (Collection, error) {
	if err := s.ensureRepo(); err != nil {
		return Collection{}, err
	}
	if collectionID <= 0 {
		return Collection{}, ErrInvalidInput
	}
	now := s.now().UTC()
	if txRepo, ok := s.repo.(transactionalUpdateRepository); ok {
		updated, err := txRepo.UpdateAuthorized(ctx, actor, collectionID, input, now)
		if err != nil {
			return Collection{}, err
		}
		updated.CanEdit = true
		return updated, nil
	}

	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return Collection{}, err
	}
	col, err := applyCollectionUpdate(actor, detail.Collection, detail.Shares, input, now)
	if err != nil {
		return Collection{}, err
	}

	updated, err := s.repo.Update(ctx, col)
	if err != nil {
		return Collection{}, err
	}
	updated.ItemCount = len(detail.Entries)
	updated.CanEdit = true
	return updated, nil
}

// Delete permanently removes a collection. Restricted to owner or admin.
func (s *Service) Delete(ctx context.Context, actor Actor, collectionID int64) error {
	if err := s.ensureRepo(); err != nil {
		return err
	}
	if collectionID <= 0 {
		return ErrInvalidInput
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		return txRepo.DeleteAuthorized(ctx, actor, collectionID)
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return err
	}
	if !canManage(actor, detail.Collection) {
		return ErrForbidden
	}
	return s.repo.Delete(ctx, collectionID)
}

// AddItems deduplicates and appends items to the end of the collection.
func (s *Service) AddItems(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64) (CollectionDetail, error) {
	if err := s.ensureRepo(); err != nil {
		return CollectionDetail{}, err
	}
	if collectionID <= 0 {
		return CollectionDetail{}, ErrInvalidInput
	}
	deduped, err := dedupPositiveItemIDs(itemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		updated, err := txRepo.AddItemsAuthorized(ctx, actor, collectionID, deduped, s.now().UTC())
		if err != nil {
			return CollectionDetail{}, err
		}
		return finalizeEditableDetail(actor, updated), nil
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if !canEdit(actor, detail.Collection, detail.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	if len(deduped) == 0 {
		return finalizeEditableDetail(actor, detail), nil
	}

	updated, err := s.repo.AddItems(ctx, collectionID, deduped, s.now().UTC())
	if err != nil {
		return CollectionDetail{}, err
	}
	return finalizeEditableDetail(actor, updated), nil
}

// RemoveItems removes matching item IDs and compacts positions cleanly to 0..N-1.
func (s *Service) RemoveItems(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64) (CollectionDetail, error) {
	if err := s.ensureRepo(); err != nil {
		return CollectionDetail{}, err
	}
	if collectionID <= 0 {
		return CollectionDetail{}, ErrInvalidInput
	}
	deduped, err := dedupPositiveItemIDs(itemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		updated, err := txRepo.RemoveItemsAuthorized(ctx, actor, collectionID, deduped, s.now().UTC())
		if err != nil {
			return CollectionDetail{}, err
		}
		return finalizeEditableDetail(actor, updated), nil
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if !canEdit(actor, detail.Collection, detail.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	if len(deduped) == 0 {
		return finalizeEditableDetail(actor, detail), nil
	}

	updated, err := s.repo.RemoveItems(ctx, collectionID, deduped, s.now().UTC())
	if err != nil {
		return CollectionDetail{}, err
	}
	return finalizeEditableDetail(actor, updated), nil
}

// ReorderItems rewrites item positions according to orderedItemIDs. Any existing
// entries omitted from orderedItemIDs remain appended in their previous order.
func (s *Service) ReorderItems(ctx context.Context, actor Actor, collectionID int64, orderedItemIDs []int64) (CollectionDetail, error) {
	if err := s.ensureRepo(); err != nil {
		return CollectionDetail{}, err
	}
	if collectionID <= 0 {
		return CollectionDetail{}, ErrInvalidInput
	}
	deduped, err := dedupPositiveItemIDs(orderedItemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		updated, err := txRepo.ReorderItemsAuthorized(ctx, actor, collectionID, deduped, s.now().UTC())
		if err != nil {
			return CollectionDetail{}, err
		}
		return finalizeEditableDetail(actor, updated), nil
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if !canEdit(actor, detail.Collection, detail.Shares) {
		return CollectionDetail{}, ErrForbidden
	}

	updated, err := s.repo.ReorderItems(ctx, collectionID, deduped, s.now().UTC())
	if err != nil {
		return CollectionDetail{}, err
	}
	return finalizeEditableDetail(actor, updated), nil
}

// SetShare grants or updates a share for targetUserID. Restricted to owner or admin.
func (s *Service) SetShare(ctx context.Context, actor Actor, collectionID, targetUserID int64, allowEdit bool) error {
	if err := s.ensureRepo(); err != nil {
		return err
	}
	if collectionID <= 0 || targetUserID <= 0 {
		return ErrInvalidInput
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		return txRepo.SetShareAuthorized(ctx, actor, collectionID, targetUserID, allowEdit, s.now().UTC())
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return err
	}
	if !canManage(actor, detail.Collection) {
		return ErrForbidden
	}
	if detail.Collection.OwnerUserID > 0 && targetUserID == detail.Collection.OwnerUserID {
		return ErrInvalidInput
	}
	return s.repo.SetShare(ctx, collectionID, targetUserID, allowEdit, s.now().UTC())
}

// RemoveShare revokes a user's share grant. Restricted to owner or admin.
func (s *Service) RemoveShare(ctx context.Context, actor Actor, collectionID, targetUserID int64) error {
	if err := s.ensureRepo(); err != nil {
		return err
	}
	if collectionID <= 0 || targetUserID <= 0 {
		return ErrInvalidInput
	}
	if txRepo, ok := s.repo.(transactionalMutationRepository); ok {
		return txRepo.RemoveShareAuthorized(ctx, actor, collectionID, targetUserID, s.now().UTC())
	}
	detail, err := s.repo.GetDetail(ctx, collectionID)
	if err != nil {
		return err
	}
	if !canManage(actor, detail.Collection) {
		return ErrForbidden
	}
	return s.repo.RemoveShare(ctx, collectionID, targetUserID, s.now().UTC())
}
