package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"sync"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed templates/*.html
var templatesFS embed.FS

// APIServer wires up the HTTP handlers. It does NOT own the reconciler lifecycle —
// it borrows the manager's client (cached, so reads are cheap) and pokes the reconciler
// through Approve/Deny helpers.
type APIServer struct {
	ControllerNamespace string
	Client              client.Client
	// APIReader bypasses the controller-runtime cache for duplicate detection,
	// where a stale negative read could otherwise admit an equivalent request.
	// Tests and small embedders may leave it nil and fall back to Client.
	APIReader     client.Reader
	Verifier      *JWTVerifier
	TokenReviewer *TokenReviewer
	Authorizer    *RequesterAuthorizer
	Broadcaster   *Broadcaster
	Reconciler    *SudoRequestReconciler // wired up at start time
	Config        *Config
	Templates     *template.Template
	requestMu     sync.Mutex
}

func (a *APIServer) controllerNamespace() string {
	return configuredControllerNamespace(a.ControllerNamespace)
}

func (a *APIServer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/health", a.healthHandler)
	mux.HandleFunc("/", a.indexHandler)
	mux.HandleFunc("/approve", a.approveHandler)
	mux.HandleFunc("/deny", a.denyHandler)
	mux.HandleFunc("/resubmit", a.resubmitHandler)
	mux.HandleFunc("/requests", a.createRequestHandler)
	mux.HandleFunc("/requests/", a.requestSubpathHandler)
	mux.HandleFunc("/profiles", a.profilesHandler)
	mux.HandleFunc("/events", a.globalEventsHandler)
}

func (a *APIServer) healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// ---- HTTP API (requester side) ----

type createRequestBody struct {
	Reason                  string               `json:"reason"`
	Command                 string               `json:"command"`
	Image                   string               `json:"image,omitempty"`
	Profile                 string               `json:"profile,omitempty"`
	Playbook                *SudoRequestPlaybook `json:"playbook,omitempty"`
	TTLSecondsAfterApproval *int32               `json:"ttlSecondsAfterApproval,omitempty"`

	// Widened pod fields — same shape as the CRD spec, carried as raw JSON so a
	// malformed item is rejected by validateSpecExtras (400) rather than failing
	// the body decode in a way that diverges from the CRD path.
	Namespace        string                 `json:"namespace,omitempty"`
	Stdin            string                 `json:"stdin,omitempty"`
	Env              []runtime.RawExtension `json:"env,omitempty"`
	EnvFrom          []runtime.RawExtension `json:"envFrom,omitempty"`
	Volumes          []runtime.RawExtension `json:"volumes,omitempty"`
	VolumeMounts     []runtime.RawExtension `json:"volumeMounts,omitempty"`
	InitContainers   []runtime.RawExtension `json:"initContainers,omitempty"`
	ImagePullSecrets []runtime.RawExtension `json:"imagePullSecrets,omitempty"`
	Privileges       SudoRequestPrivileges  `json:"privileges,omitempty"`
}

type requestStatusResponse struct {
	UID                       string                `json:"uid"`
	Name                      string                `json:"name"`
	Phase                     string                `json:"phase"`
	Requester                 string                `json:"requester"`
	SubmittedBy               string                `json:"submittedBy,omitempty"`
	RetryOfUID                string                `json:"retryOfUID,omitempty"`
	SupersededByUID           string                `json:"supersededByUID,omitempty"`
	Command                   string                `json:"command"`
	Playbook                  *SudoRequestPlaybook  `json:"playbook,omitempty"`
	Image                     string                `json:"image"`
	Profile                   string                `json:"profile,omitempty"`
	PreflightWarnings         []string              `json:"preflightWarnings,omitempty"`
	Namespace                 string                `json:"namespace"`
	ClusterAdmin              bool                  `json:"clusterAdmin"`
	ApprovedBy                string                `json:"approvedBy,omitempty"`
	ApprovedAt                string                `json:"approvedAt,omitempty"`
	DeniedBy                  string                `json:"deniedBy,omitempty"`
	DeniedAt                  string                `json:"deniedAt,omitempty"`
	DenialReason              string                `json:"denialReason,omitempty"`
	FailureReason             string                `json:"failureReason,omitempty"`
	ExitCode                  *int32                `json:"exitCode,omitempty"`
	OutputSecretRef           string                `json:"outputSecretRef,omitempty"`
	OutputCaptureState        string                `json:"outputCaptureState,omitempty"`
	OutputDeliveryState       string                `json:"outputDeliveryState,omitempty"`
	OutputFailureReason       string                `json:"outputFailureReason,omitempty"`
	OutputTotalBytes          *int64                `json:"outputTotalBytes,omitempty"`
	OutputRetainedBytes       *int64                `json:"outputRetainedBytes,omitempty"`
	OutputSHA256              string                `json:"outputSHA256,omitempty"`
	Summary                   string                `json:"summary,omitempty"`
	PermissionAssessment      *PermissionAssessment `json:"permissionAssessment,omitempty"`
	PermissionAssessmentState string                `json:"permissionAssessmentState,omitempty"`
}

// createRequestHandler is POST /requests. The SA bearer token is authenticated
// via TokenReview, then authorized for the dedicated HTTP-submission permission
// via SubjectAccessReview. On success, it returns the CR UID + name.
// spec.requester is server-stamped to the authenticated username, so the
// requester can't spoof another agent's identity via the HTTP path.
func (a *APIServer) createRequestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	identity, err := a.authenticateBearer(r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	allowed, _, err := a.Authorizer.AuthorizeSubmit(r.Context(), identity)
	if err != nil {
		http.Error(w, "request authorization unavailable", http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var body createRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Command == "" || body.Reason == "" {
		http.Error(w, "command and reason are required", http.StatusBadRequest)
		return
	}
	if err := validateCommandSyntax(body.Command); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sr := &SudoRequest{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "http-",
			Namespace:    a.controllerNamespace(),
		},
		Spec: SudoRequestSpec{
			Requester:               identity.Username,
			SubmittedBy:             identity.Username,
			Reason:                  body.Reason,
			Command:                 body.Command,
			Image:                   body.Image,
			Profile:                 body.Profile,
			Playbook:                body.Playbook,
			TTLSecondsAfterApproval: body.TTLSecondsAfterApproval,
			Namespace:               body.Namespace,
			Stdin:                   body.Stdin,
			Env:                     body.Env,
			EnvFrom:                 body.EnvFrom,
			Volumes:                 body.Volumes,
			VolumeMounts:            body.VolumeMounts,
			InitContainers:          body.InitContainers,
			ImagePullSecrets:        body.ImagePullSecrets,
			Privileges:              body.Privileges,
		},
	}
	if _, _, _, err = resolveAndPreflight(sr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateSpecExtras(sr, a.controllerNamespace()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validatePlaybookSpec(sr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.requestMu.Lock()
	defer a.requestMu.Unlock()
	if duplicate, err := a.findPendingDuplicate(r.Context(), sr); err != nil {
		http.Error(w, "check pending duplicates: "+err.Error(), http.StatusInternalServerError)
		return
	} else if duplicate != nil {
		writeCreateResponse(w, duplicate, true)
		return
	}
	if err := a.Client.Create(r.Context(), sr); err != nil {
		http.Error(w, "create: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeCreateResponse(w, sr, false)
}

func writeCreateResponse(w http.ResponseWriter, sr *SudoRequest, duplicate bool) {
	w.Header().Set("Content-Type", "application/json")
	response := map[string]any{
		"uid": string(sr.UID), "name": sr.Name, "duplicate": duplicate,
		"retryOfUID": sr.Spec.RetryOfUID, "image": imageFor(sr),
	}
	if profile := profileFor(sr); profile != "" {
		response["profile"] = profile
	}
	warnings := sr.Status.PreflightWarnings
	if len(warnings) == 0 {
		_, _, warnings, _ = resolveAndPreflight(sr)
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}
	_ = json.NewEncoder(w).Encode(response)
}

// profilesHandler publishes the controller-owned catalog used to resolve
// friendly aliases. Authentication matches request submission; the response is
// machine-readable and includes the exact digest and conservative metadata.
func (a *APIServer) profilesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	identity, err := a.authenticateBearer(r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	allowed, _, err := a.Authorizer.AuthorizeSubmit(r.Context(), identity)
	if err != nil {
		http.Error(w, "request authorization unavailable", http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"default":  DefaultExecutorProfile,
		"profiles": listExecutorProfiles(),
	})
}

// requestSubpathHandler routes requester-owned status/output/events reads and
// explicit POST /requests/{uid}/retry resubmissions.
func (a *APIServer) requestSubpathHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/requests/")
	parts := strings.SplitN(rest, "/", 2)
	uid := parts[0]
	if uid == "" {
		http.Error(w, "missing uid", http.StatusBadRequest)
		return
	}

	identity, err := a.authenticateBearer(r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	sr, err := a.findByUID(r.Context(), types.UID(uid))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if sr.Spec.Requester != identity.Username {
		http.Error(w, "forbidden: not the requester", http.StatusForbidden)
		return
	}

	subpath := ""
	if len(parts) == 2 {
		subpath = parts[1]
	}
	switch subpath {
	case "":
		a.serveStatus(w, sr)
	case "retry":
		a.retryRequester(w, r, sr, identity)
	case "output":
		a.serveOutput(w, r, sr)
	case "events":
		a.serveEvents(w, r, sr)
	default:
		http.NotFound(w, r)
	}
}

func (a *APIServer) serveStatus(w http.ResponseWriter, sr *SudoRequest) {
	resp := requestStatusResponse{
		UID:                       string(sr.UID),
		Name:                      sr.Name,
		Phase:                     sr.Status.Phase,
		Requester:                 sr.Spec.Requester,
		SubmittedBy:               submittedByFor(sr),
		RetryOfUID:                sr.Spec.RetryOfUID,
		SupersededByUID:           sr.Status.SupersededByUID,
		Command:                   sr.Spec.Command,
		Playbook:                  sr.Spec.Playbook,
		Image:                     imageFor(sr),
		Profile:                   profileFor(sr),
		PreflightWarnings:         sr.Status.PreflightWarnings,
		Namespace:                 executorNamespace(sr, a.controllerNamespace()),
		ClusterAdmin:              clusterAdminEnabled(sr, a.controllerNamespace()),
		ApprovedBy:                sr.Status.ApprovedBy,
		DeniedBy:                  sr.Status.DeniedBy,
		DenialReason:              sr.Status.DenialReason,
		FailureReason:             sr.Status.FailureReason,
		ExitCode:                  sr.Status.ExitCode,
		OutputSecretRef:           sr.Status.OutputSecretRef,
		OutputCaptureState:        sr.Status.OutputCaptureState,
		OutputDeliveryState:       sr.Status.OutputDeliveryState,
		OutputFailureReason:       sr.Status.OutputFailureReason,
		OutputTotalBytes:          sr.Status.OutputTotalBytes,
		OutputRetainedBytes:       sr.Status.OutputRetainedBytes,
		OutputSHA256:              sr.Status.OutputSHA256,
		Summary:                   sr.Status.Summary,
		PermissionAssessment:      sr.Status.PermissionAssessment,
		PermissionAssessmentState: sr.Status.PermissionAssessmentState,
	}
	if sr.Status.ApprovedAt != nil {
		resp.ApprovedAt = sr.Status.ApprovedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	if sr.Status.DeniedAt != nil {
		resp.DeniedAt = sr.Status.DeniedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *APIServer) serveOutput(w http.ResponseWriter, r *http.Request, sr *SudoRequest) {
	if sr.Status.OutputSecretRef == "" {
		http.Error(w, "output not available yet", http.StatusConflict)
		return
	}
	var sec corev1.Secret
	if err := a.Client.Get(r.Context(), client.ObjectKey{Namespace: a.controllerNamespace(), Name: sr.Status.OutputSecretRef}, &sec); err != nil {
		http.Error(w, "fetch output: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(sec.Data["output"])
}

func (a *APIServer) serveEvents(w http.ResponseWriter, r *http.Request, sr *SudoRequest) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	// Subscribe BEFORE reading state to close the race where a terminal
	// transition happens between snapshot emission and Subscribe(). Any phase
	// change after this point is guaranteed to land in our channel; the
	// re-fetch below is what defines "now" for the snapshot.
	ch, cancel := a.Broadcaster.Subscribe(string(sr.UID))
	defer cancel()

	// Re-read state under the subscription. If the phase transitioned between
	// the caller's findByUID and here, we'll either see it now (and return
	// after emitting a terminal snapshot) or pick it up off the channel.
	if fresh, err := a.findByUID(r.Context(), sr.UID); err == nil {
		sr = fresh
	}

	snap := Event{Type: "snapshot", Phase: sr.Status.Phase, ExitCode: sr.Status.ExitCode, OutputSecretRef: sr.Status.OutputSecretRef, DenialReason: sr.Status.DenialReason, FailureReason: sr.Status.FailureReason, OutputCaptureState: sr.Status.OutputCaptureState, OutputDeliveryState: sr.Status.OutputDeliveryState, OutputFailureReason: sr.Status.OutputFailureReason, OutputTotalBytes: sr.Status.OutputTotalBytes, OutputRetainedBytes: sr.Status.OutputRetainedBytes, OutputSHA256: sr.Status.OutputSHA256}
	writeSSE(w, snap)
	flusher.Flush()

	if isTerminalPhase(sr.Status.Phase) {
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			writeSSE(w, ev)
			flusher.Flush()
			if isTerminalPhase(ev.Phase) {
				return
			}
		}
	}
}

func writeSSE(w http.ResponseWriter, ev Event) {
	buf, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(buf))
}

func isTerminalPhase(p string) bool {
	switch p {
	case PhaseExecuted, PhaseFailed, PhaseDenied, PhaseExpired:
		return true
	}
	return false
}

// authenticateBearer extracts and validates a SA bearer token via TokenReview,
// requiring our audience.
func (a *APIServer) authenticateBearer(r *http.Request) (authv1.UserInfo, error) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return authv1.UserInfo{}, errors.New("missing bearer token")
	}
	tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if tok == "" {
		return authv1.UserInfo{}, errors.New("empty bearer token")
	}
	return a.TokenReviewer.Review(r.Context(), tok, RequesterTokenAudience)
}

// ---- HTML approve/deny (human side) ----

type indexView struct {
	User      string
	UserEmail string
	Pending   []SudoRequest
	History   []SudoRequest
}

func (a *APIServer) renderErrorPage(w http.ResponseWriter, status int, title, message string, claims *HumanClaims) {
	view := resultView{
		Title:   title,
		Message: message,
		Variant: "error",
	}
	if claims != nil {
		view.User = claims.PreferredUsername
		view.UserEmail = claims.Email
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if a.Templates != nil {
		_ = a.Templates.ExecuteTemplate(w, "result.html", view)
		return
	}
	_, _ = fmt.Fprintf(
		w,
		"<!doctype html><html lang=\"en\"><meta charset=\"utf-8\"><title>%s</title><body><h1>%s</h1><p>%s</p><p><a href=\"/\">Back to home</a></p></body></html>",
		template.HTMLEscapeString(title),
		template.HTMLEscapeString(title),
		template.HTMLEscapeString(message),
	)
}

func (a *APIServer) indexHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		a.renderErrorPage(w, http.StatusNotFound, "Page not found", "There is no page at that address.", nil)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		a.renderErrorPage(w, http.StatusMethodNotAllowed, "Method not allowed", "Open the Sudo Service dashboard using your browser.", nil)
		return
	}
	claims, err := a.authenticateHuman(r)
	if err != nil {
		a.renderErrorPage(w, http.StatusUnauthorized, "Authentication required", "Sign in to access Sudo Service: "+err.Error(), nil)
		return
	}
	if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", fmt.Sprintf("Requires membership in group %q.", a.Config.AdminGroup), claims)
		return
	}

	var list SudoRequestList
	if err := a.Client.List(r.Context(), &list, client.InNamespace(a.controllerNamespace())); err != nil {
		a.renderErrorPage(w, http.StatusInternalServerError, "Unable to load requests", "Could not list requests: "+err.Error(), claims)
		return
	}

	sort.Slice(list.Items, func(i, j int) bool {
		return list.Items[i].CreationTimestamp.After(list.Items[j].CreationTimestamp.Time)
	})

	view := indexView{
		User:      claims.PreferredUsername,
		UserEmail: claims.Email,
	}

	for _, sr := range list.Items {
		if sr.Status.Phase == PhasePending {
			view.Pending = append(view.Pending, sr)
		} else if sr.Status.Phase != "" {
			if len(view.History) < 20 {
				view.History = append(view.History, sr)
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.Templates.ExecuteTemplate(w, "index.html", view)
}

type approveView struct {
	UID                     string
	Token                   string
	Requester               string
	SubmittedBy             string
	RetryOfUID              string
	SupersededByUID         string
	Phase                   string
	CanResubmit             bool
	Reason                  string
	Command                 string
	Playbook                *SudoRequestPlaybook
	Image                   string
	Profile                 string
	PreflightWarnings       []string
	Stdin                   string
	Extras                  specExtrasView
	PodTemplate             string
	Summary                 string
	PermissionRequest       string
	PermissionEffects       []string
	AssessmentModel         string
	AssessmentPromptVersion string
	AssessmentSchemaVersion string
	CreatedAt               string
	User                    string
	UserEmail               string
	Error                   string
	CSRFToken               string
}

const csrfCookieName = "__Host-sudo_service_csrf"

// resultView backs result.html, the styled confirmation page shown after an
// approve or deny action.
type resultView struct {
	Title     string
	Message   string
	UID       string
	LinkUID   bool
	Variant   string // "success" or "error"
	User      string
	UserEmail string
}

func (a *APIServer) approveHandler(w http.ResponseWriter, r *http.Request) {
	claims, err := a.authenticateHuman(r)
	if err != nil {
		a.renderErrorPage(w, http.StatusUnauthorized, "Authentication required", "Sign in to access Sudo Service: "+err.Error(), nil)
		return
	}
	if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", fmt.Sprintf("Requires membership in group %q.", a.Config.AdminGroup), claims)
		return
	}

	switch r.Method {
	case http.MethodGet:
		a.renderApprovePage(w, r, claims)
	case http.MethodPost:
		a.handleApprovePost(w, r, claims)
	default:
		a.renderErrorPage(w, http.StatusMethodNotAllowed, "Method not allowed", "Open a request from the home page to review or approve it.", claims)
	}
}

func (a *APIServer) renderApprovePage(w http.ResponseWriter, r *http.Request, claims *HumanClaims) {
	id := r.URL.Query().Get("id")
	token := r.URL.Query().Get("t")
	if id == "" {
		a.renderErrorPage(w, http.StatusBadRequest, "No request specified", "Choose a request from the home page to review it.", claims)
		return
	}

	var sr *SudoRequest
	var err error
	if token != "" {
		sr, err = a.Reconciler.VerifyApprovalToken(r.Context(), types.UID(id), token)
		if errors.Is(err, errApprovalTokenExpired) && claims.IsInGroup(a.Config.AdminGroup) {
			sr, err = a.findByUID(r.Context(), types.UID(id))
			if err == nil && sr.Status.Phase == PhasePending {
				token = ""
			}
		}
	} else if claims.IsInGroup(a.Config.AdminGroup) {
		sr, err = a.findByUID(r.Context(), types.UID(id))
	} else {
		a.renderErrorPage(w, http.StatusUnauthorized, "Authentication required", "An approval token or administrator membership is required.", claims)
		return
	}

	csrfToken, csrfErr := ensureCSRFCookie(w, r)
	view := approveView{
		UID: id, Token: token,
		User: claims.PreferredUsername, UserEmail: claims.Email,
		CSRFToken: csrfToken,
	}
	if csrfErr != nil {
		view.Error = "could not prepare the approval form"
	}
	if err != nil {
		view.Error = err.Error()
	} else {
		view.Requester = sr.Spec.Requester
		view.SubmittedBy = submittedByFor(sr)
		view.RetryOfUID = sr.Spec.RetryOfUID
		view.SupersededByUID = sr.Status.SupersededByUID
		view.Phase = sr.Status.Phase
		view.CanResubmit = adminRetryable(sr.Status.Phase) && sr.Status.SupersededByUID == ""
		view.Reason = sr.Spec.Reason
		view.Command = sr.Spec.Command
		view.Playbook = sr.Spec.Playbook
		view.Image = imageFor(sr)
		view.Profile = profileFor(sr)
		view.PreflightWarnings = sr.Status.PreflightWarnings
		view.Stdin = sr.Spec.Stdin
		view.Extras = newSpecExtrasView(sr, false, a.controllerNamespace())
		// Ground-truth pod spec (raw — the approve page is OIDC-protected). On the
		// off chance it can't render, the curated rows above still stand.
		if tmpl, err := displayPodTemplate(sr, false, a.controllerNamespace()); err == nil {
			view.PodTemplate = tmpl
		}
		view.Summary = sr.Status.Summary
		if assessment := sr.Status.PermissionAssessment; assessment != nil {
			view.PermissionRequest = assessment.Request
			view.PermissionEffects = make([]string, len(assessment.Effects))
			for i, effect := range assessment.Effects {
				view.PermissionEffects[i] = permissionEffectLabel(effect)
			}
			view.AssessmentModel = assessment.Model
			view.AssessmentPromptVersion = assessment.PromptVersion
			view.AssessmentSchemaVersion = assessment.SchemaVersion
		}
		view.CreatedAt = sr.CreationTimestamp.UTC().Format("2006-01-02T15:04:05Z")
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.Templates.ExecuteTemplate(w, "approve.html", view)
}

func (a *APIServer) resubmitHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.renderErrorPage(w, http.StatusMethodNotAllowed, "Page cannot be opened directly", "Open a past request from the home page to resubmit it.", nil)
		return
	}
	claims, err := a.authenticateHuman(r)
	if err != nil {
		a.renderErrorPage(w, http.StatusUnauthorized, "Authentication required", "Sign in to access Sudo Service: "+err.Error(), nil)
		return
	}
	a.resubmitHandlerWithClaims(w, r, claims)
}

func (a *APIServer) resubmitHandlerWithClaims(w http.ResponseWriter, r *http.Request, claims *HumanClaims) {
	if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", fmt.Sprintf("Requires membership in group %q.", a.Config.AdminGroup), claims)
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderErrorPage(w, http.StatusBadRequest, "Invalid form submission", "Reload the page and try again.", claims)
		return
	}
	if err := validateCSRF(r); err != nil {
		a.renderErrorPage(w, http.StatusForbidden, "Form session expired", "Reload the request and try again ("+err.Error()+").", claims)
		return
	}
	source, err := a.findByUID(r.Context(), types.UID(r.Form.Get("id")))
	if err != nil {
		a.renderErrorPage(w, http.StatusNotFound, "Request not found", "Could not find the source request: "+err.Error(), claims)
		return
	}
	actor := claims.PreferredUsername
	if actor == "" {
		actor = claims.Subject
	}
	a.requestMu.Lock()
	successor, _, retryErr := a.retryRequest(r.Context(), source, actor, true)
	a.requestMu.Unlock()
	if retryErr != nil {
		var duplicate *pendingDuplicateError
		if errors.As(retryErr, &duplicate) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusConflict)
			_ = a.Templates.ExecuteTemplate(w, "result.html", resultView{
				Title:   "Equivalent request already pending",
				Message: "Use the active request below instead of creating another retry.",
				UID:     string(duplicate.UID), LinkUID: true, Variant: "error",
				User: claims.PreferredUsername, UserEmail: claims.Email,
			})
			return
		}
		a.renderErrorPage(w, http.StatusConflict, "Could not resubmit request", retryErr.Error(), claims)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.Templates.ExecuteTemplate(w, "result.html", resultView{
		Title: "Resubmitted", Message: "A new request was created for explicit review.",
		UID: string(successor.UID), LinkUID: true, Variant: "success",
		User: claims.PreferredUsername, UserEmail: claims.Email,
	})
}

func (a *APIServer) handleApprovePost(w http.ResponseWriter, r *http.Request, claims *HumanClaims) {
	if err := r.ParseForm(); err != nil {
		a.renderErrorPage(w, http.StatusBadRequest, "Invalid form submission", "Reload the page and try again.", claims)
		return
	}
	id := r.Form.Get("id")
	token := r.Form.Get("t")
	if err := validateCSRF(r); err != nil {
		a.renderErrorPage(w, http.StatusForbidden, "Form session expired", "Reload the request and try again ("+err.Error()+").", claims)
		return
	}

	if token != "" {
		if _, err := a.Reconciler.VerifyApprovalToken(r.Context(), types.UID(id), token); err != nil {
			if !errors.Is(err, errApprovalTokenExpired) || !claims.IsInGroup(a.Config.AdminGroup) {
				a.renderErrorPage(w, http.StatusBadRequest, "Approval link invalid", "Approval token check failed: "+err.Error(), claims)
				return
			}
		}
	} else if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", "Administrator membership is required for token-less approval.", claims)
		return
	}

	approvedBy := claims.PreferredUsername
	if approvedBy == "" {
		approvedBy = claims.Subject
	}
	if err := a.Reconciler.Approve(r.Context(), types.UID(id), approvedBy); err != nil {
		a.renderErrorPage(w, http.StatusInternalServerError, "Could not approve request", err.Error(), claims)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.Templates.ExecuteTemplate(w, "result.html", resultView{
		Title:     "Approved",
		Message:   "This request will execute shortly.",
		UID:       id,
		Variant:   "success",
		User:      claims.PreferredUsername,
		UserEmail: claims.Email,
	})
}

func (a *APIServer) denyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.renderErrorPage(w, http.StatusMethodNotAllowed, "Page cannot be opened directly", "Open a pending request from the home page to deny it.", nil)
		return
	}
	claims, err := a.authenticateHuman(r)
	if err != nil {
		a.renderErrorPage(w, http.StatusUnauthorized, "Authentication required", "Sign in to access Sudo Service: "+err.Error(), nil)
		return
	}
	if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", fmt.Sprintf("Requires membership in group %q.", a.Config.AdminGroup), claims)
		return
	}
	a.denyHandlerWithClaims(w, r, claims)
}

func (a *APIServer) denyHandlerWithClaims(w http.ResponseWriter, r *http.Request, claims *HumanClaims) {
	if err := r.ParseForm(); err != nil {
		a.renderErrorPage(w, http.StatusBadRequest, "Invalid form submission", "Reload the page and try again.", claims)
		return
	}
	id := r.Form.Get("id")
	token := r.Form.Get("t")
	reason := r.Form.Get("reason")
	if err := validateCSRF(r); err != nil {
		a.renderErrorPage(w, http.StatusForbidden, "Form session expired", "Reload the request and try again ("+err.Error()+").", claims)
		return
	}

	if token != "" {
		if _, err := a.Reconciler.VerifyApprovalToken(r.Context(), types.UID(id), token); err != nil {
			if !errors.Is(err, errApprovalTokenExpired) || !claims.IsInGroup(a.Config.AdminGroup) {
				a.renderErrorPage(w, http.StatusBadRequest, "Approval link invalid", "Approval token check failed: "+err.Error(), claims)
				return
			}
		}
	} else if !claims.IsInGroup(a.Config.AdminGroup) {
		a.renderErrorPage(w, http.StatusForbidden, "Access denied", "Administrator membership is required for token-less denial.", claims)
		return
	}

	deniedBy := claims.PreferredUsername
	if deniedBy == "" {
		deniedBy = claims.Subject
	}
	if err := a.Reconciler.Deny(r.Context(), types.UID(id), deniedBy, reason); err != nil {
		a.renderErrorPage(w, http.StatusInternalServerError, "Could not deny request", err.Error(), claims)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = a.Templates.ExecuteTemplate(w, "result.html", resultView{
		Title:     "Denied",
		Message:   "The requester has been notified.",
		UID:       id,
		Variant:   "error",
		User:      claims.PreferredUsername,
		UserEmail: claims.Email,
	})
}

func ensureCSRFCookie(w http.ResponseWriter, r *http.Request) (string, error) {
	var token string
	if existing, err := r.Cookie(csrfCookieName); err == nil && existing.Value != "" {
		token = existing.Value
	} else {
		var err error
		token, err = randomToken(32)
		if err != nil {
			return "", err
		}
	}
	// Refresh Max-Age on every rendered form. Reusing the token keeps multiple
	// concurrently-open review tabs valid while giving each render a full review
	// window before the browser expires the cookie.
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookieName, Value: token, Path: "/", Secure: true,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: PendingRequestTTL,
	})
	return token, nil
}

func validateCSRF(r *http.Request) error {
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || cookie.Value == "" {
		return errors.New("missing CSRF cookie")
	}
	formToken := r.Form.Get("csrf_token")
	if formToken == "" || !constantTimeEqual(cookie.Value, formToken) {
		return errors.New("invalid CSRF token")
	}
	return nil
}

// authenticateHuman extracts the JWT from the request and verifies it against Keycloak's JWKS.
// In oauth2-proxy mode, the JWT is in X-Auth-Request-Id-Token or -Access-Token; we IGNORE
// X-Auth-Request-{User,Groups,Email} (forgeable) and re-derive identity from the verified claims.
// In DIY OIDC mode, the JWT is in our own signed session cookie. (Stub for now — production runs
// with oauth2-proxy.)
//
// Order matters: ID tokens are the canonical OIDC identity source and reliably carry
// aud=<client_id>; Keycloak access tokens require a custom audience mapper to do the same
// (default access-token aud is "account"). Prefer the ID token, fall back to the access token,
// then to a raw Authorization: Bearer (handy for ad-hoc curl testing).
func (a *APIServer) authenticateHuman(r *http.Request) (*HumanClaims, error) {
	candidates := make([]string, 0, 3)
	if v := r.Header.Get("X-Auth-Request-Id-Token"); v != "" {
		candidates = append(candidates, v)
	}
	if v := r.Header.Get("X-Auth-Request-Access-Token"); v != "" {
		candidates = append(candidates, v)
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		candidates = append(candidates, strings.TrimPrefix(auth, "Bearer "))
	}
	if len(candidates) == 0 {
		return nil, errors.New("no JWT in request")
	}
	var lastErr error
	for _, raw := range candidates {
		claims, err := a.Verifier.Verify(r.Context(), raw)
		if err == nil {
			return claims, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("JWT verification failed: %w", lastErr)
}

func (a *APIServer) globalEventsHandler(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	claims, err := a.authenticateHuman(r)
	if err != nil {
		http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if !claims.IsInGroup(a.Config.AdminGroup) {
		http.Error(w, fmt.Sprintf("forbidden: requires group %q", a.Config.AdminGroup), http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	ch, cancel := a.Broadcaster.SubscribeAll()
	defer cancel()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			writeSSE(w, ev)
			flusher.Flush()
		}
	}
}

// findByUID lists SudoRequests in the controller namespace and returns the matching one.
// Use the direct reader when configured so a UID returned by uncached duplicate
// detection is immediately available to status and output endpoints as well.
func (a *APIServer) findByUID(ctx context.Context, uid types.UID) (*SudoRequest, error) {
	var list SudoRequestList
	reader := a.APIReader
	if reader == nil {
		reader = a.Client
	}
	if err := reader.List(ctx, &list, client.InNamespace(a.controllerNamespace())); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].UID == uid {
			return &list.Items[i], nil
		}
	}
	return nil, apierrors.NewNotFound(GroupVersionResource.GroupResource(), string(uid))
}
