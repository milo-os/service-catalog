// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

type slackRecorder struct {
	mu     sync.Mutex
	bodies []string
	status int
}

func (s *slackRecorder) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodies = append(s.bodies, string(body))
	if s.status != 0 {
		w.WriteHeader(s.status)
	}
}

func (s *slackRecorder) posts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

type reviewFixture struct {
	now         time.Time
	entitlement *servicesv1alpha1.ServiceEntitlement
	svc         *servicesv1alpha1.Service
	project     *resourcemanagerv1alpha1.Project
	consumer    client.Client
	root        client.Client
}

func newReviewFixture(t *testing.T, created time.Time, requestMessage string) *reviewFixture {
	t.Helper()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	entitlement := &servicesv1alpha1.ServiceEntitlement{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "ai-edge",
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: servicesv1alpha1.ServiceEntitlementSpec{
			ServiceRef:     servicesv1alpha1.ServiceRef{Name: "ai-edge"},
			RequestMessage: requestMessage,
		},
	}
	svc := &servicesv1alpha1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "ai-edge"},
		Spec: servicesv1alpha1.ServiceSpec{
			ServiceName: "ai-edge.datumapis.com",
			DisplayName: "AI Edge",
		},
	}
	project := &resourcemanagerv1alpha1.Project{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "acme-web",
			Annotations: map[string]string{displayNameAnnotation: "Acme Web"},
		},
		Spec: resourcemanagerv1alpha1.ProjectSpec{
			OwnerRef: resourcemanagerv1alpha1.OwnerReference{Kind: "Organization", Name: "acme"},
		},
	}
	org := &resourcemanagerv1alpha1.Organization{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "acme",
			Annotations: map[string]string{displayNameAnnotation: "Acme <Corp>"},
		},
	}

	scheme := testScheme()
	return &reviewFixture{
		now:         now,
		entitlement: entitlement,
		svc:         svc,
		project:     project,
		consumer:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(entitlement.DeepCopy()).Build(),
		root:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(org).Build(),
	}
}

func (f *reviewFixture) notify(t *testing.T, n *ReviewNotifier) error {
	t.Helper()
	n.now = func() time.Time { return f.now }
	if err := f.consumer.Get(context.Background(), client.ObjectKeyFromObject(f.entitlement), f.entitlement); err != nil {
		t.Fatalf("get entitlement: %v", err)
	}
	return n.notifyPendingReview(context.Background(), f.consumer, f.root, f.entitlement, f.svc, f.project)
}

func TestNotifyPendingReviewPostsOnce(t *testing.T) {
	rec := &slackRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	f := newReviewFixture(t, time.Date(2026, 12, 14, 11, 55, 0, 0, time.UTC), "We want to run\n<!channel> inference")
	n := &ReviewNotifier{SlackWebhookURL: srv.URL, StaffPortalURL: "https://staff.example.test/"}

	if err := f.notify(t, n); err != nil {
		t.Fatalf("first notify: %v", err)
	}
	if err := f.notify(t, n); err != nil {
		t.Fatalf("second notify: %v", err)
	}

	posts := rec.posts()
	if len(posts) != 1 {
		t.Fatalf("got %d Slack posts, want 1", len(posts))
	}
	if f.entitlement.Annotations[reviewNotifiedAnnotation] == "" {
		t.Fatalf("entitlement is missing the %s annotation", reviewNotifiedAnnotation)
	}

	var msg slackMessage
	if err := json.Unmarshal([]byte(posts[0]), &msg); err != nil {
		t.Fatalf("decode Slack payload: %v", err)
	}
	body := msg.Attachments[0].Blocks[0].Text.Text
	for _, want := range []string{
		"Service: <https://staff.example.test/admin/service-catalog/ai-edge/approvals|AI Edge>",
		"Organization: <https://staff.example.test/customers/organizations/acme|Acme &lt;Corp&gt;>",
		"Project: <https://staff.example.test/customers/projects/acme-web|Acme Web>",
		"Their note: We want to run &lt;!channel&gt; inference",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("message is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(posts[0], "<!channel>") {
		t.Errorf("customer text reached Slack unescaped: %s", posts[0])
	}
}

func TestNotifyPendingReviewSkips(t *testing.T) {
	cases := []struct {
		name    string
		created time.Duration
		webhook bool
	}{
		{name: "no webhook configured", created: -time.Minute, webhook: false},
		{name: "request older than the max age", created: -25 * time.Hour, webhook: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &slackRecorder{}
			srv := httptest.NewServer(http.HandlerFunc(rec.handler))
			defer srv.Close()

			f := newReviewFixture(t, time.Time{}, "")
			f.entitlement.CreationTimestamp = metav1.NewTime(f.now.Add(tc.created))
			f.consumer = fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(f.entitlement.DeepCopy()).Build()

			n := &ReviewNotifier{StaffPortalURL: "https://staff.example.test"}
			if tc.webhook {
				n.SlackWebhookURL = srv.URL
			}
			if err := f.notify(t, n); err != nil {
				t.Fatalf("notify: %v", err)
			}
			if got := len(rec.posts()); got != 0 {
				t.Fatalf("got %d Slack posts, want 0", got)
			}
		})
	}
}

func TestNotifyPendingReviewRetriesAfterSlackFailure(t *testing.T) {
	rec := &slackRecorder{status: http.StatusInternalServerError}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	f := newReviewFixture(t, time.Date(2026, 12, 14, 11, 55, 0, 0, time.UTC), "")
	n := &ReviewNotifier{SlackWebhookURL: srv.URL + "/services/T000/B000/secret", StaffPortalURL: "https://staff.example.test"}

	err := f.notify(t, n)
	if err == nil {
		t.Fatal("expected an error when Slack fails")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error leaks the webhook URL: %v", err)
	}
	if f.entitlement.Annotations[reviewNotifiedAnnotation] != "" {
		t.Fatal("annotation recorded although Slack refused the post")
	}

	rec.mu.Lock()
	rec.status = http.StatusOK
	rec.mu.Unlock()
	if err := f.notify(t, n); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := len(rec.posts()); got != 2 {
		t.Fatalf("got %d Slack posts, want 2", got)
	}
}
