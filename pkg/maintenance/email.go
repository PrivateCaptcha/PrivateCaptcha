package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	htmltpl "html/template"
	"log/slog"
	texttpl "text/template"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/billing"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/email"
	"github.com/jpillora/backoff"
)

type RegisterEmailTemplatesJob struct {
	Templates []*common.EmailTemplate
	Store     db.Implementor
}

var _ common.OneOffJob = (*RegisterEmailTemplatesJob)(nil)

func (j *RegisterEmailTemplatesJob) Name() string {
	return "register_email_templates_job"
}
func (j *RegisterEmailTemplatesJob) InitialPause() time.Duration {
	return 20 * time.Second
}
func (j *RegisterEmailTemplatesJob) NewParams() any {
	return struct{}{}
}

func (j *RegisterEmailTemplatesJob) RunOnce(ctx context.Context, params any) error {
	var anyError error

	for _, tpl := range j.Templates {
		if _, err := j.Store.Impl().CreateNotificationTemplate(ctx, tpl.Name(), tpl.ContentHTML(), tpl.ContentText(), tpl.Hash()); err != nil {
			slog.ErrorContext(ctx, "Failed to upsert notification template", "name", tpl.Name(), common.ErrAttr(err))
			anyError = err
		}
	}

	return anyError
}

type UserEmailNotificationsJob struct {
	// this is the "actual" interval since we will be running as a DB-locked distributed job
	RunInterval   time.Duration
	Store         db.Implementor
	Templates     []*common.EmailTemplate
	Sender        email.Sender
	ChunkSize     int
	MaxAttempts   int
	ReplyToEmail  common.ConfigItem
	PlanService   billing.PlanService
	EmailVerifier common.EmailVerifier
	CDNURL        string
	PortalURL     string
	UserIDs       map[int32]struct{}
}

var _ common.PeriodicJob = (*UserEmailNotificationsJob)(nil)

const notificationUpdateTimeout = 5 * time.Second

func (j *UserEmailNotificationsJob) Timeout() time.Duration {
	return 5 * time.Minute
}

func (j *UserEmailNotificationsJob) Interval() time.Duration {
	return 15 * time.Minute
}

func (j *UserEmailNotificationsJob) Jitter() time.Duration {
	return 5 * time.Minute
}

func (j *UserEmailNotificationsJob) Trigger() <-chan struct{} {
	return nil
}

func (j *UserEmailNotificationsJob) Name() string {
	return "user_email_notifications_job"
}

func groupNotificationsByTemplate(ctx context.Context, notifications []*dbgen.GetPendingUserNotificationsRow) (map[string][]*dbgen.GetPendingUserNotificationsRow, []int32) {
	result := make(map[string][]*dbgen.GetPendingUserNotificationsRow, len(notifications)/2)
	var orphanedIDs []int32

	for _, n := range notifications {
		un := &n.UserNotification
		if !un.TemplateID.Valid {
			slog.ErrorContext(ctx, "Skipping notification template with orphaned hash", "nid", un.ID)
			orphanedIDs = append(orphanedIDs, un.ID)
			continue
		}

		hash := un.TemplateID.String
		result[hash] = append(result[hash], n)
	}

	return result, orphanedIDs
}

func indexTemplates(ctx context.Context, templates []*common.EmailTemplate) map[string]*common.EmailTemplate {
	tplMap := make(map[string]*common.EmailTemplate, len(templates))
	for _, tpl := range templates {
		hash := tpl.Hash()
		if _, ok := tplMap[hash]; ok {
			slog.ErrorContext(ctx, "Found two templates with the same hash", "hash", hash, "name", tpl.Name())
			continue
		}
		tplMap[hash] = tpl
	}
	return tplMap
}

type preparedNotificationTemplate struct {
	htmlTemplate *htmltpl.Template
	textTemplate *texttpl.Template
	name         string
}

func (j *UserEmailNotificationsJob) retrieveTemplate(ctx context.Context,
	templates map[string]*common.EmailTemplate,
	templateHash string) (*preparedNotificationTemplate, error) {
	hlog := slog.With("hash", templateHash)
	var contentHTML string
	var contentText string
	var name string
	itpl, ok := templates[templateHash]
	if ok {
		contentHTML, contentText = itpl.ContentHTML(), itpl.ContentText()
		name = itpl.Name()
	} else {
		hlog.WarnContext(ctx, "Template is not found locally")
		if dbTemplate, err := j.Store.Impl().RetrieveNotificationTemplate(ctx, templateHash); err == nil {
			contentHTML, contentText = dbTemplate.ContentHtml, dbTemplate.ContentText
			name = dbTemplate.Name
		} else {
			hlog.ErrorContext(ctx, "Failed to retrieve template from DB", common.ErrAttr(err))
			return nil, err
		}
	}

	nt := &preparedNotificationTemplate{name: name}

	if len(contentHTML) > 0 {
		if tplHTML, err := htmltpl.New("NotificationHTML").Funcs(email.Functions()).Parse(contentHTML); err != nil {
			hlog.ErrorContext(ctx, "Failed to parse HTML template", "name", name, common.ErrAttr(err))
			return nil, err
		} else {
			nt.htmlTemplate = tplHTML
		}
	}

	if len(contentText) > 0 {
		if tplText, err := texttpl.New("NotificationText").Funcs(email.Functions()).Parse(contentText); err != nil {
			hlog.ErrorContext(ctx, "Failed to parse text template", "name", name, common.ErrAttr(err))
			return nil, err
		} else {
			nt.textTemplate = tplText
		}
	}

	hlog.InfoContext(ctx, "Parsed templates", "name", name)

	return nt, nil
}

func (j *UserEmailNotificationsJob) retrievePendingNotifications(ctx context.Context, params *UserEmailNotificationsParams) ([]*dbgen.GetPendingUserNotificationsRow, error) {
	// just for safety, we fetch overlapping segments, but it will be filtered out on the way
	since := time.Now().UTC().Add(-(params.RunInterval + j.Interval() + j.Jitter()))
	notifications, err := j.Store.Impl().RetrievePendingUserNotifications(ctx, since, params.ChunkSize, params.MaxAttempts)
	if err != nil {
		return nil, err
	}

	if len(notifications) == 0 {
		slog.DebugContext(ctx, "No pending notifications", "since", since)
		return notifications, nil
	}

	if len(j.UserIDs) == 0 {
		return notifications, nil
	}

	filtered := make([]*dbgen.GetPendingUserNotificationsRow, 0, len(notifications))
	for _, n := range notifications {
		shouldAdd := false
		if n.UserNotification.UserID.Valid {
			if _, ok := j.UserIDs[n.UserNotification.UserID.Int32]; ok {
				shouldAdd = true
			}
		}

		if shouldAdd {
			filtered = append(filtered, n)
		}
	}

	return filtered, nil
}

type UserEmailNotificationsParams struct {
	RunInterval time.Duration `json:"run_interval"`
	ChunkSize   int           `json:"chunk_size"`
	MaxAttempts int           `json:"max_attempts"`
}

func (j *UserEmailNotificationsJob) NewParams() any {
	return &UserEmailNotificationsParams{
		RunInterval: j.RunInterval,
		ChunkSize:   j.ChunkSize,
		MaxAttempts: j.MaxAttempts,
	}
}

// NOTE: we should NOT refactor this into "while we have pending notifications {}" loop because some notifications
// are unprocessable by design (e.g. "subscribed-only" notifications for users who don't have subscriptions), therefore
// there are cases when there will always be "pending" notifications.
// If we are not managing to process all of them, we need to modify ChunkSize and Interval (or Lock Interval) instead
func (j *UserEmailNotificationsJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*UserEmailNotificationsParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*UserEmailNotificationsParams)
	}

	// TODO: Monitor pending notifications count in Postgres
	// so we will know if we have enough processing capacity
	notifications, err := j.retrievePendingNotifications(ctx, p)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve pending user notifications", common.ErrAttr(err))
		return err
	}

	if len(notifications) == 0 {
		return nil
	}

	templates := indexTemplates(ctx, j.Templates)

	b := &backoff.Backoff{
		Min:    50 * time.Millisecond,
		Max:    1 * time.Second,
		Factor: 2,
		Jitter: true,
	}

	groups, orphanedIDs := groupNotificationsByTemplate(ctx, notifications)
	for hash, group := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}

		tpl, err := j.retrieveTemplate(ctx, templates, hash)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to get notifications template", common.ErrAttr(err))
			continue
		}

		// Save each group's progress before moving on to the next template.
		processedIDs, attempted := j.processNotificationsChunk(ctx, tpl, group, b)
		j.updateNotifications(ctx, group[:attempted], processedIDs)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if len(orphanedIDs) > 0 {
		// Orphaned notifications are eventually excluded by the attempt limit.
		return j.Store.Impl().MarkUserNotificationsAttempted(ctx, orphanedIDs)
	}

	return nil
}

func (j *UserEmailNotificationsJob) updateNotifications(ctx context.Context,
	notifications []*dbgen.GetPendingUserNotificationsRow,
	processedIDs []int32) {
	// Record accepted messages even if the job was canceled during the next send.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notificationUpdateTimeout)
	defer cancel()

	if err := j.Store.Impl().MarkUserNotificationsProcessed(ctx, processedIDs, time.Now().UTC()); err != nil {
		slog.ErrorContext(ctx, "Failed to mark notifications processed", common.ErrAttr(err))

		if markErr := j.Store.Impl().MarkUserNotificationsAttempted(ctx, processedIDs); markErr != nil {
			slog.ErrorContext(ctx, "Failed to mark sent notifications attempted", common.ErrAttr(markErr))
			// Both updates failed. Include sent notifications in the final attempt below.
			processedIDs = nil
		}
	}

	recorded := make(map[int32]struct{}, len(processedIDs))
	for _, id := range processedIDs {
		recorded[id] = struct{}{}
	}

	attemptedIDs := make([]int32, 0, max(0, len(notifications)-len(recorded)))
	for _, n := range notifications {
		id := n.UserNotification.ID
		if _, ok := recorded[id]; !ok {
			attemptedIDs = append(attemptedIDs, id)
		}
	}

	if err := j.Store.Impl().MarkUserNotificationsAttempted(ctx, attemptedIDs); err != nil {
		slog.ErrorContext(ctx, "Failed to update failed notifications", common.ErrAttr(err))
	}
}

func isValidUserNotification(un *dbgen.UserNotification) bool {
	return len(un.Subject) > 0 &&
		len(un.ReferenceID) > 0 &&
		un.ScheduledAt.Valid &&
		un.TemplateID.Valid
}

func (j *UserEmailNotificationsJob) processNotificationsChunk(ctx context.Context,
	tpl *preparedNotificationTemplate,
	notifications []*dbgen.GetPendingUserNotificationsRow,
	b *backoff.Backoff) (processedIDs []int32, attempted int) {
	replyToEmail := j.ReplyToEmail.Value()
	processedIDs = make([]int32, 0, len(notifications))

	for i, n := range notifications {
		if ctx.Err() != nil {
			return processedIDs, i
		}

		un := &n.UserNotification
		nlog := slog.With("notifID", un.ID, "template_id", un.TemplateID.String, "template_name", tpl.name)
		nlog.Log(ctx, common.LevelTrace, "Processing notification", "attempts", un.ProcessingAttempts, "subject", un.Subject, "userID", un.UserID.Int32)

		msg := j.prepareNotification(ctx, nlog, tpl, n, replyToEmail)
		if msg == nil {
			continue
		}
		if ctx.Err() != nil {
			return processedIDs, i
		}
		if err := j.Sender.SendEmail(ctx, msg); err != nil {
			if errors.Is(err, ctx.Err()) {
				return processedIDs, i
			}
			nlog.ErrorContext(ctx, "Failed to send notification email", common.ErrAttr(err))
			continue
		}

		nlog.DebugContext(ctx, "Processed user notification")
		processedIDs = append(processedIDs, un.ID)

		// Back off after a successful send only if another notification follows.
		if next := i + 1; next < len(notifications) {
			select {
			case <-ctx.Done():
				slog.WarnContext(ctx, "Job context cancelled", common.ErrAttr(ctx.Err()))
				return processedIDs, next
			case <-time.After(b.Duration()):
			}
		}
	}

	return processedIDs, len(notifications)
}

func (j *UserEmailNotificationsJob) prepareNotification(ctx context.Context, nlog *slog.Logger,
	tpl *preparedNotificationTemplate, n *dbgen.GetPendingUserNotificationsRow, replyToEmail string) *email.Message {
	un := &n.UserNotification
	if !isValidUserNotification(un) {
		nlog.WarnContext(ctx, "Skipping invalid user notification")
		return nil
	}

	if un.RequiresSubscription.Valid {
		// The attempt limit bounds retries when the subscription status doesn't match.
		isActive := n.Status.Valid && j.PlanService.IsSubscriptionActive(n.Status.String)
		if isActive != un.RequiresSubscription.Bool {
			nlog.WarnContext(ctx, "Skipping user notification without matching subscription status",
				"userID", un.UserID.Int32, "expected", un.RequiresSubscription.Bool,
				"actual", isActive, "subscID", n.SubscriptionID.Int32)
			return nil
		}
	}

	var data map[string]any
	if err := json.Unmarshal(un.Payload, &data); err != nil {
		nlog.ErrorContext(ctx, "Failed to parse notification context", common.ErrAttr(err))
		return nil
	}
	data["CDNURL"] = j.CDNURL
	data["PortalURL"] = j.PortalURL
	data["CurrentYear"] = time.Now().Year()

	var htmlBody, textBody bytes.Buffer
	if tpl.htmlTemplate != nil {
		if err := tpl.htmlTemplate.Execute(&htmlBody, data); err != nil {
			nlog.ErrorContext(ctx, "Failed to execute HTML template with notification context", common.ErrAttr(err))
			return nil
		}
	}
	if tpl.textTemplate != nil {
		if err := tpl.textTemplate.Execute(&textBody, data); err != nil {
			nlog.ErrorContext(ctx, "Failed to execute Text template with notification context", common.ErrAttr(err))
			return nil
		}
	}

	msg := &email.Message{
		Subject:  un.Subject,
		EmailTo:  n.UserEmail,
		NameFrom: common.PrivateCaptchaTeam,
		ReplyTo:  replyToEmail,
		HTMLBody: htmlBody.String(),
		TextBody: textBody.String(),
	}
	if un.EmailFrom.Valid {
		msg.EmailFrom = un.EmailFrom.String
	}
	if un.ReplyToEmail.Valid {
		msg.ReplyTo = un.ReplyToEmail.String
	}
	if n.NotificationEmail.Valid && n.NotificationEmail.String != "" && j.EmailVerifier != nil {
		if err := j.EmailVerifier.VerifyEmail(ctx, n.NotificationEmail.String); err == nil {
			msg.EmailTo = n.NotificationEmail.String
		} else {
			nlog.WarnContext(ctx, "Skipping invalid notification email", "email", n.NotificationEmail.String, common.ErrAttr(err))
		}
	}
	return msg
}

type CleanupUserNotificationsJob struct {
	Store              db.Implementor
	NotificationMonths int
	TemplateMonths     int
}

var _ common.PeriodicJob = (*CleanupUserNotificationsJob)(nil)

type CleanupUserNotificationsParams struct {
	NotificationMonths int `json:"notification_months"`
	TemplateMonths     int `json:"template_months"`
}

func (j *CleanupUserNotificationsJob) NewParams() any {
	return &CleanupUserNotificationsParams{
		NotificationMonths: j.NotificationMonths,
		TemplateMonths:     j.TemplateMonths,
	}
}

func (j *CleanupUserNotificationsJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*CleanupUserNotificationsParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*CleanupUserNotificationsParams)
	}

	var anyError error

	tnow := time.Now().UTC()

	if err := j.Store.Impl().DeleteSentUserNotifications(ctx, tnow.AddDate(0, -p.NotificationMonths, 0)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete sent user notifications", common.ErrAttr(err))
		anyError = err
	}

	if err := j.Store.Impl().DeleteUnsentUserNotifications(ctx, tnow.AddDate(0, -p.NotificationMonths, 0)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete UNsent user notifications", common.ErrAttr(err))
		anyError = err
	}

	// we delete notification templates only if there're no dangling references in
	// user_notifications table so the date should be smaller than the other two
	templateUpdatedBefore := tnow.AddDate(0, -p.TemplateMonths, 0)
	notifDeliveredBefore := tnow.AddDate(0, -p.TemplateMonths, 0)
	if err := j.Store.Impl().DeleteUnusedNotificationTemplates(ctx, notifDeliveredBefore, templateUpdatedBefore); err != nil {
		slog.ErrorContext(ctx, "Failed to delete unused notification templates", common.ErrAttr(err))
		anyError = err
	}

	return anyError
}

func (j *CleanupUserNotificationsJob) Trigger() <-chan struct{} {
	return nil
}

func (j *CleanupUserNotificationsJob) Timeout() time.Duration {
	return 1 * time.Minute
}

func (j *CleanupUserNotificationsJob) Interval() time.Duration {
	return 3 * time.Hour
}

func (j *CleanupUserNotificationsJob) Jitter() time.Duration {
	return 1 * time.Hour
}
func (j *CleanupUserNotificationsJob) Name() string {
	return "cleanup_user_notifications_job"
}
