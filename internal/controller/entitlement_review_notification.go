// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

// reviewNotifiedAnnotation records that staff were told a GatedByProvider
// request is waiting for a decision, so each request is announced once.
const reviewNotifiedAnnotation = "services.miloapis.com/review-notified"

// reviewNotificationMaxAge bounds how old a pending request can be and still
// be announced, so a first rollout doesn't post every request that was
// already waiting.
const reviewNotificationMaxAge = 24 * time.Hour

const displayNameAnnotation = "kubernetes.io/display-name"

// ReviewNotifier posts a Slack message when a consumer asks for a service
// that needs a provider's approval.
//
// The post is sent at least once: the annotation recording it is written
// after Slack accepts the message, and if that write fails the retry posts
// again. A duplicate is better than a request nobody knows is waiting.
type ReviewNotifier struct {
	// SlackWebhookURL is the Slack incoming webhook. Empty disables posting.
	SlackWebhookURL string
	// StaffPortalURL is the staff portal's base URL, for links in the message.
	StaffPortalURL string
	// HTTPClient calls Slack. Nil uses a client with a 10 second timeout.
	HTTPClient *http.Client

	now func() time.Time
}

func (n *ReviewNotifier) enabled() bool {
	return n != nil && n.SlackWebhookURL != ""
}

// notifyPendingReview announces a pending GatedByProvider request once.
func (n *ReviewNotifier) notifyPendingReview(
	ctx context.Context,
	consumerClient client.Client,
	rootClient client.Reader,
	entitlement *servicesv1alpha1.ServiceEntitlement,
	svc *servicesv1alpha1.Service,
	project *resourcemanagerv1alpha1.Project,
) error {
	if !n.enabled() || entitlement.Annotations[reviewNotifiedAnnotation] != "" {
		return nil
	}
	logger := log.FromContext(ctx)

	requestedAt := entitlement.CreationTimestamp.Time
	if n.clock().Sub(requestedAt) > reviewNotificationMaxAge {
		logger.V(1).Info("pending request is too old to announce", "requestedAt", requestedAt)
		return nil
	}

	if err := n.postToSlack(ctx, n.reviewMessage(ctx, rootClient, entitlement, svc, project)); err != nil {
		return fmt.Errorf("failed to post pending review for ServiceEntitlement %q to Slack: %w", entitlement.Name, err)
	}

	before := entitlement.DeepCopy()
	if entitlement.Annotations == nil {
		entitlement.Annotations = map[string]string{}
	}
	entitlement.Annotations[reviewNotifiedAnnotation] = n.clock().UTC().Format(time.RFC3339)
	if err := consumerClient.Patch(ctx, entitlement, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("failed to record review notification on ServiceEntitlement: %w", err)
	}

	logger.Info("staff notified of pending service access request", "service", svc.Spec.ServiceName)
	return nil
}

func (n *ReviewNotifier) reviewMessage(
	ctx context.Context,
	rootClient client.Reader,
	entitlement *servicesv1alpha1.ServiceEntitlement,
	svc *servicesv1alpha1.Service,
	project *resourcemanagerv1alpha1.Project,
) slackMessage {
	base := strings.TrimRight(n.StaffPortalURL, "/")

	serviceName := svc.Spec.DisplayName
	if serviceName == "" {
		serviceName = svc.Spec.ServiceName
	}
	reviewURL := fmt.Sprintf("%s/admin/service-catalog/%s/approvals", base, url.PathEscape(svc.Name))

	projectName := project.Name
	projectURL := fmt.Sprintf("%s/customers/projects/%s", base, url.PathEscape(projectName))
	lines := []string{
		"Service: " + slackLink(reviewURL, serviceName),
	}

	if orgName := project.Spec.OwnerRef.Name; orgName != "" {
		orgDisplay := orgName
		var org resourcemanagerv1alpha1.Organization
		if err := rootClient.Get(ctx, client.ObjectKey{Name: orgName}, &org); err == nil {
			orgDisplay = displayNameOr(org.Annotations, orgName)
		} else {
			log.FromContext(ctx).V(1).Info("could not read organization for review message", "organization", orgName, "error", err.Error())
		}
		orgURL := fmt.Sprintf("%s/customers/organizations/%s", base, url.PathEscape(orgName))
		lines = append(lines, "Organization: "+slackLink(orgURL, orgDisplay))
	}

	lines = append(lines, "Project: "+slackLink(projectURL, displayNameOr(project.Annotations, projectName)))

	if note := strings.TrimSpace(entitlement.Spec.RequestMessage); note != "" {
		lines = append(lines, "Their note: "+slackEscape(strings.Join(strings.Fields(note), " ")))
	}

	lines = append(lines, fmt.Sprintf("They can't use it until someone approves the request in the %s.",
		slackLink(reviewURL, "staff portal")))

	const title = "Service access needs review"
	return slackMessage{
		Text:   fmt.Sprintf("%s: %s", title, slackEscape(serviceName)),
		Blocks: []slackBlock{mrkdwnSection("*" + title + "*")},
		Attachments: []slackAttachment{{
			Color:  "#e8833a",
			Blocks: []slackBlock{mrkdwnSection(strings.Join(lines, "\n"))},
		}},
	}
}

func (n *ReviewNotifier) postToSlack(ctx context.Context, payload slackMessage) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshalling Slack payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.SlackWebhookURL, bytes.NewReader(body))
	if err != nil {
		// The parse error quotes the URL, which is the credential.
		return errors.New("building Slack request: invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")

	httpClient := n.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return n.slackRequestError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("slack webhook returned %s", resp.Status)
	}
	return nil
}

// slackRequestError describes a failed webhook call without the webhook URL,
// which is the credential and which net/http puts in its error message.
func (n *ReviewNotifier) slackRequestError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return errors.New("calling Slack webhook: request timed out")
		}
		err = urlErr.Err
	}

	msg := strings.ReplaceAll(err.Error(), n.SlackWebhookURL, "[webhook URL]")
	if u, perr := url.Parse(n.SlackWebhookURL); perr == nil && len(u.Path) > 1 {
		msg = strings.ReplaceAll(msg, u.Path, "/[redacted]")
	}
	return fmt.Errorf("calling Slack webhook: %s", msg)
}

func (n *ReviewNotifier) clock() time.Time {
	if n.now != nil {
		return n.now()
	}
	return time.Now()
}

func displayNameOr(annotations map[string]string, fallback string) string {
	if name := strings.TrimSpace(annotations[displayNameAnnotation]); name != "" {
		return name
	}
	return fallback
}

type slackMessage struct {
	Text        string            `json:"text"`
	Blocks      []slackBlock      `json:"blocks"`
	Attachments []slackAttachment `json:"attachments,omitempty"`
}

type slackAttachment struct {
	Color  string       `json:"color"`
	Blocks []slackBlock `json:"blocks"`
}

type slackBlock struct {
	Type string     `json:"type"`
	Text *slackText `json:"text,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func mrkdwnSection(text string) slackBlock {
	return slackBlock{Type: "section", Text: &slackText{Type: "mrkdwn", Text: text}}
}

// slackEscape escapes the characters Slack's mrkdwn treats as control
// characters, so customer-supplied text can't inject links or mentions.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func slackLink(target, text string) string {
	safe := strings.NewReplacer("|", "%7C", "<", "%3C", ">", "%3E").Replace(target)
	return fmt.Sprintf("<%s|%s>", safe, slackEscape(text))
}
