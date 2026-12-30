package engagement

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/openpost/backend/internal/inboxactivity"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/organizationguard"
	"github.com/uptrace/bun"
)

const (
	// Comment reads per job. Media left over keep their previous count and are
	// read by the next job, one minute later.
	nativeCommentReadsPerJob = 10
	// Of those, reads of media whose count did not change. Media left over wait
	// for the next sweep, so an account spends at most 60 of these an hour.
	nativeCommentRereadsPerJob = 5
	// Time a job keeps back from rereads to store what it already read.
	nativeCommentCommitMargin = 10 * time.Second
	// Below the five-minute engagement sweep, so every sweep collects again.
	nativeCommentCadence = 4 * time.Minute
	nativeCommentCatchUp = time.Minute
	// Matches the owned-post collection window.
	nativeCommentMaxAge = 90 * 24 * time.Hour
)

// nativeCommentCheckpoint is the feed cursor: the last comment count read for
// each recent media item, and when it was last read. A generation reset clears
// it, which reads every media item with comments once more.
type nativeCommentCheckpoint struct {
	Version int                  `json:"v"`
	Counts  map[string]int       `json:"counts"`
	ReadAt  map[string]time.Time `json:"read_at,omitempty"`
}

type nativeCommentPlan struct {
	read       []platform.InstagramMediaSummary
	reread     []platform.InstagramMediaSummary
	checkpoint nativeCommentCheckpoint
	deferred   bool
}

type nativeMediaComments struct {
	media    platform.InstagramMediaSummary
	comments []platform.Comment
	reread   bool
}

func decodeNativeCommentCheckpoint(cursor string) nativeCommentCheckpoint {
	var checkpoint nativeCommentCheckpoint
	if cursor == "" || json.Unmarshal([]byte(cursor), &checkpoint) != nil || checkpoint.Version != 1 {
		return nativeCommentCheckpoint{}
	}
	return checkpoint
}

func encodeNativeCommentCheckpoint(checkpoint nativeCommentCheckpoint) (string, error) {
	raw, err := json.Marshal(checkpoint)
	return string(raw), err
}

// planNativeCommentReads reads a media item when its comment count differs from
// the last count read, or when it is new and has comments. The count alone
// misses a comment that replaces a deleted one, so media with comments are also
// reread on the owned-post cadence, longest unread first, when the changed ones
// leave room. Media published through OpenPost belong to owned-post collection and
// are skipped.
func planNativeCommentReads(previous nativeCommentCheckpoint, media []platform.InstagramMediaSummary, owned map[string]bool, now time.Time) nativeCommentPlan {
	plan := nativeCommentPlan{checkpoint: nativeCommentCheckpoint{Version: 1, Counts: map[string]int{}, ReadAt: map[string]time.Time{}}}
	for _, item := range media {
		if owned[item.ID] || (!item.PublishedAt.IsZero() && item.PublishedAt.Before(now.Add(-nativeCommentMaxAge))) {
			continue
		}
		last, seen := previous.Counts[item.ID]
		readAt, read := previous.ReadAt[item.ID]
		if read {
			plan.checkpoint.ReadAt[item.ID] = readAt
		}
		if item.CommentsCount == last {
			plan.checkpoint.Counts[item.ID] = last
			// A minute early, so a sweep that starts slightly sooner than the last
			// one does not skip a turn.
			if last > 0 && !now.Before(readAt.Add(engagementCadence(item.PublishedAt, now, false)-time.Minute)) {
				plan.reread = append(plan.reread, item)
			}
			continue
		}
		if seen {
			plan.checkpoint.Counts[item.ID] = last
		}
		if len(plan.read) == nativeCommentReadsPerJob {
			plan.deferred = true
			continue
		}
		plan.read = append(plan.read, item)
	}
	slices.SortStableFunc(plan.reread, func(a, b platform.InstagramMediaSummary) int {
		return previous.ReadAt[a.ID].Compare(previous.ReadAt[b.ID])
	})
	plan.reread = plan.reread[:min(nativeCommentRereadsPerJob, nativeCommentReadsPerJob-len(plan.read), len(plan.reread))]
	return plan
}

func (s *Service) ownedInstagramMedia(ctx context.Context, accountID string, media []platform.InstagramMediaSummary) (map[string]bool, error) {
	owned := map[string]bool{}
	if len(media) == 0 {
		return owned, nil
	}
	ids := make([]string, 0, len(media))
	for _, item := range media {
		ids = append(ids, item.ID)
	}
	var external []string
	if err := s.db.NewSelect().Model((*models.Rendition)(nil)).Column("external_id").
		Where("social_account_id=? AND status=? AND external_id IN (?)", accountID, models.RenditionStatusPublished, bun.List(ids)).Scan(ctx, &external); err != nil {
		return nil, err
	}
	for _, id := range external {
		owned[id] = true
	}
	return owned, nil
}

// collectInstagramNativeComments lists the account's recent media in one
// request and reads comments where the count changed or a reread is due.
// Comments are stored exactly like webhook-delivered comments on media
// published outside OpenPost.
func (s *Service) collectInstagramNativeComments(ctx context.Context, input accountActivityJob, token string) error {
	state, authority, adapter, err := s.activityCheckpoint(ctx, s.db, input)
	if errors.Is(err, errActivityChanged) || errors.Is(err, errActivityInactive) {
		return nil
	}
	if err != nil {
		return err
	}
	reader, ok := adapter.(platform.InstagramNativeCommentReader)
	if !ok {
		return s.collectAccountActivity(ctx, input, token)
	}
	media, err := reader.ListRecentMedia(ctx, token, authority.Account.AccountID)
	if err != nil {
		return s.recordActivityFailure(ctx, state, err)
	}
	owned, err := s.ownedInstagramMedia(ctx, authority.Account.ID, media)
	if err != nil {
		return err
	}
	planned := s.now()
	plan := planNativeCommentReads(decodeNativeCommentCheckpoint(state.Cursor), media, owned, planned)
	reads := make([]nativeMediaComments, 0, len(plan.read))
	var failure error
	for _, item := range plan.read {
		comments, err := reader.ListComments(ctx, token, authority.Account.AccountID, item.ID)
		if err != nil {
			failure = err
			break
		}
		reads = append(reads, nativeMediaComments{media: item, comments: comments})
		plan.checkpoint.Counts[item.ID] = item.CommentsCount
		plan.checkpoint.ReadAt[item.ID] = planned
	}
	if failure == nil {
		reads = append(reads, rereadNativeComments(ctx, reader, token, authority.Account, plan, planned)...)
	}
	cursor, err := encodeNativeCommentCheckpoint(plan.checkpoint)
	if err != nil {
		return err
	}
	next := nativeCommentCadence
	if plan.deferred {
		next = nativeCommentCatchUp
	}
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := organizationguard.LockWorkspace(ctx, tx, authority.Account.WorkspaceID); err != nil {
			return err
		}
		current, latest, _, err := s.activityCheckpoint(ctx, tx, input)
		if err != nil {
			return err
		}
		if current.Cursor != state.Cursor || latest.Account.GrantedScopes != authority.Account.GrantedScopes {
			return errActivityChanged
		}
		for _, read := range reads {
			known, err := knownRereadComments(ctx, tx, latest.Account.ID, read)
			if err != nil {
				return err
			}
			for _, comment := range read.comments {
				if known[comment.ID] && !comment.IsOurs {
					continue
				}
				comment.ConversationID = read.media.ID
				// Comments written before this feed started are history, not news.
				created := platform.ProviderTime(comment.CreatedAt)
				notify := created.IsZero() || !created.Before(current.CreatedAt)
				if err := s.persistExternalInstagramComment(ctx, tx, latest.Account, comment, read.media.Permalink, read.media.ID, notify); err != nil {
					return err
				}
			}
		}
		now := s.now()
		_, err = tx.NewUpdate().Model((*models.EngagementAccountSyncState)(nil)).
			Set("cursor=?", cursor).Set("status=?", "ok").Set("error_code=?", "").Set("error_message=?", "").
			Set("last_attempted_at=?", now).Set("last_success_at=?", now).Set("next_sync_at=?", now.Add(next)).Set("updated_at=?", now).
			Where("social_account_id=? AND feed=? AND generation=?", input.AccountID, input.Feed, input.Generation).Exec(ctx)
		return err
	})
	if errors.Is(err, errActivityChanged) || errors.Is(err, errActivityInactive) {
		return nil
	}
	if err != nil {
		return err
	}
	if failure != nil {
		return s.recordActivityFailure(ctx, state, failure)
	}
	return nil
}

// rereadNativeComments is best effort: the count gives no sign that these media
// changed, so an error or a slow response must not fail the feed or cost the
// job the comments it already read. The read time is recorded before the
// outcome, so media that keep failing do not hold the front of the queue.
func rereadNativeComments(ctx context.Context, reader platform.InstagramNativeCommentReader, token string, account models.SocialAccount, plan nativeCommentPlan, planned time.Time) []nativeMediaComments {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-nativeCommentCommitMargin))
		defer cancel()
	}
	var reads []nativeMediaComments
	for _, item := range plan.reread {
		if ctx.Err() != nil {
			break
		}
		plan.checkpoint.ReadAt[item.ID] = planned
		comments, err := reader.ListComments(ctx, token, account.AccountID, item.ID)
		if err != nil {
			status, code, _, _ := classifyEngagementReadError(err)
			log.Printf("[Engagement] comment reread failed account=%s media=%s status=%s code=%s %s", account.ID, item.ID, status, code, platform.ProviderErrorDiagnostic(err))
			break
		}
		reads = append(reads, nativeMediaComments{media: item, comments: comments, reread: true})
	}
	return reads
}

// knownRereadComments lists the comments already stored for reread media.
// Storing them again would refresh every open Inbox without news.
func knownRereadComments(ctx context.Context, tx bun.Tx, accountID string, read nativeMediaComments) (map[string]bool, error) {
	known := map[string]bool{}
	if !read.reread {
		return known, nil
	}
	var ids []string
	if err := tx.NewSelect().Model((*models.EngagementItem)(nil)).Column("remote_id").
		Where("social_account_id=? AND conversation_remote_id=?", accountID, read.media.ID).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	for _, id := range ids {
		known[id] = true
	}
	return known, nil
}

// persistExternalInstagramComment stores a comment on media published outside
// OpenPost. Webhook delivery and polling share it, so a comment seen by both
// keeps one Inbox item and one notification.
func (s *Service) persistExternalInstagramComment(ctx context.Context, tx bun.Tx, account models.SocialAccount, comment platform.Comment, permalink, postID string, notify bool) error {
	item, isNew, err := persistEngagementComment(ctx, tx, models.Rendition{}, account, comment, s.now())
	if err != nil {
		return err
	}
	if item.ID == "" {
		return nil
	}
	subject := inboxactivity.EngagementSubject{Kind: "comment", RemoteID: postID, URL: safeExternalURL(permalink)}
	raw, err := json.Marshal(subject)
	if err != nil {
		return err
	}
	item.SubjectJSON = string(raw)
	if err := saveEngagementItem(ctx, tx, item); err != nil {
		return err
	}
	if isNew && notify && s.notifications != nil {
		return s.notifyAccountActivity(ctx, tx, account, item)
	}
	return nil
}
