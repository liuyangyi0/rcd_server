package app

import (
	"context"
	"errors"
	"testing"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/store"
)

func stringPtr(value string) *string {
	return &value
}

func assertSourceFieldError(t *testing.T, err error, wantField string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected FieldError (%q), got nil", wantField)
	}
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("error %v does not unwrap to domain.ErrInvalid (422)", err)
	}
	var fieldErr *domain.FieldError
	if !errors.As(err, &fieldErr) {
		t.Fatalf("error %T (%v) is not *domain.FieldError", err, err)
	}
	if wantField != "" && fieldErr.Field != wantField {
		t.Fatalf("FieldError.Field = %q, want %q (err=%v)", fieldErr.Field, wantField, err)
	}
}

func TestValidateSourceMutationSecurityAndCredentials(t *testing.T) {
	runtime := seededRuntime(t)
	ctx := context.Background()

	base := func() api.SourceMutation {
		return api.SourceMutation{
			ID:             "source-c",
			GroupID:        "line",
			Name:           "Source C",
			Endpoint:       "opc.tcp://10.0.0.2:4841",
			SecurityPolicy: "None",
			SecurityMode:   "None",
			Enabled:        true,
		}
	}

	rejected := []struct {
		name      string
		mutate    func(*api.SourceMutation)
		wantField string
	}{
		{
			name: "none_orphaned_password_empty_username",
			mutate: func(m *api.SourceMutation) {
				m.Username = ""
				m.Password = stringPtr("pwd")
			},
			wantField: "password",
		},
		{
			name: "none_orphaned_password_whitespace_username",
			mutate: func(m *api.SourceMutation) {
				m.Username = "   "
				m.Password = stringPtr("pwd")
			},
			wantField: "password",
		},
		{
			name: "secure_orphaned_password_empty_username",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
				m.Username = ""
				m.Password = stringPtr("pwd")
			},
			wantField: "password",
		},
		{
			name: "secure_orphaned_password_whitespace_username",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
				m.Username = "   "
				m.Password = stringPtr("pwd")
			},
			wantField: "password",
		},
		{
			name: "basic256sha256_with_none_mode",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "None"
			},
			wantField: "security",
		},
		{
			name: "none_with_sign_and_encrypt_mode",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "None"
				m.SecurityMode = "SignAndEncrypt"
			},
			wantField: "security",
		},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			mutation := base()
			tc.mutate(&mutation)
			assertSourceFieldError(t, validateSourceMutation(mutation), tc.wantField)
			_, err := runtime.CreateSource(ctx, mutation)
			assertSourceFieldError(t, err, tc.wantField)
		})
	}

	accepted := []struct {
		name   string
		mutate func(*api.SourceMutation)
	}{
		{
			name:   "none_anonymous_nil_password",
			mutate: func(*api.SourceMutation) {},
		},
		{
			name: "none_anonymous_empty_password",
			mutate: func(m *api.SourceMutation) {
				m.Password = stringPtr("")
			},
		},
		{
			name: "none_with_username",
			mutate: func(m *api.SourceMutation) {
				m.Username = "user1"
			},
		},
		{
			name: "none_with_username_and_password",
			mutate: func(m *api.SourceMutation) {
				m.Username = "user1"
				m.Password = stringPtr("pwd")
			},
		},
		{
			name: "none_uri_with_username",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "http://opcfoundation.org/UA/SecurityPolicy#None"
				m.SecurityMode = "None"
				m.Username = "user1"
			},
		},
		{
			name: "default_empty_security_with_username",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = ""
				m.SecurityMode = ""
				m.Username = "user1"
			},
		},
		{
			name: "secure_anonymous",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
			},
		},
		{
			name: "secure_anonymous_clear_password",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
				m.Password = stringPtr("")
			},
		},
		{
			name: "secure_username_and_password",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
				m.Username = "user1"
				m.Password = stringPtr("pwd")
			},
		},
		{
			name: "secure_username_without_password",
			mutate: func(m *api.SourceMutation) {
				m.SecurityPolicy = "Basic256Sha256"
				m.SecurityMode = "SignAndEncrypt"
				m.Username = "user1"
			},
		},
	}

	for _, tc := range accepted {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			mutation := base()
			tc.mutate(&mutation)
			if err := validateSourceMutation(mutation); err != nil {
				t.Fatalf("validateSourceMutation() error = %v, want nil", err)
			}
		})
	}

	// End-to-end CreateSource supports None/None with username and password (legacy lower compatibility).
	createdNone, err := runtime.CreateSource(ctx, api.SourceMutation{
		ID:             "source-none-auth",
		GroupID:        "line",
		Name:           "Legacy None Auth",
		Endpoint:       "opc.tcp://10.0.0.5:4841",
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "user1",
		Password:       stringPtr("pwd"),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateSource(None/None + username/password) error = %v", err)
	}
	if !createdNone.HasPassword || createdNone.Username != "user1" || createdNone.SecurityPolicy != "None" || createdNone.SecurityMode != "None" {
		t.Fatalf("created None/None auth source = %#v", createdNone)
	}
}

func TestUpdateSourceSecurityDowngradeAndCredentialValidation(t *testing.T) {
	runtime := seededRuntime(t)
	ctx := context.Background()

	created, err := runtime.CreateSource(ctx, api.SourceMutation{
		ID:             "source-secure",
		GroupID:        "line",
		Name:           "Secure Source",
		Endpoint:       "opc.tcp://10.0.0.2:4841",
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "user1",
		Password:       stringPtr("secret"),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateSource() error = %v", err)
	}
	if !created.HasPassword || created.Revision != 1 {
		t.Fatalf("created source = %#v", created)
	}

	// Downgrading to None/None without clearing or re-entering the stored password is rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "",
		Password:       nil,
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "password")

	// Downgrading to None/None while keeping username and leaving password nil is rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "user1",
		Password:       nil,
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "password")

	// Downgrading to None/None while supplying a non-empty password with empty username is rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "",
		Password:       stringPtr("secret"),
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "password")

	// Clearing username while keeping the stored password on Basic256Sha256 must be rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "",
		Password:       nil,
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "password")

	// Supplying a new password with empty username on Basic256Sha256 must be rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "",
		Password:       stringPtr("new-secret"),
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "password")

	// Invalid security combination Basic256Sha256 + None must be rejected (422).
	_, err = runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           created.Name,
		Endpoint:       created.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "None",
		Username:       "user1",
		Password:       nil,
		Enabled:        true,
	})
	assertSourceFieldError(t, err, "security")

	// Metadata-only update preserves stored credentials on Basic256Sha256/SignAndEncrypt.
	renamed, err := runtime.UpdateSource(ctx, created.ID, created.Revision, api.SourceMutation{
		ID:             created.ID,
		GroupID:        created.GroupID,
		Name:           "Secure Source Renamed",
		Endpoint:       created.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "user1",
		Password:       nil,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("metadata update error = %v", err)
	}
	if !renamed.HasPassword || renamed.Username != "user1" {
		t.Fatalf("renamed source = %#v", renamed)
	}
	storedUser, storedPass, err := runtime.repo.SourceCredential(ctx, created.ID)
	if err != nil || storedUser != "user1" || storedPass != "secret" {
		t.Fatalf("stored credential after rename = %q/%q, err=%v", storedUser, storedPass, err)
	}

	// Downgrading to None/None while explicitly re-entering username+password succeeds.
	downgradedWithCreds, err := runtime.UpdateSource(ctx, renamed.ID, renamed.Revision, api.SourceMutation{
		ID:             renamed.ID,
		GroupID:        renamed.GroupID,
		Name:           renamed.Name,
		Endpoint:       renamed.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "user1",
		Password:       stringPtr("legacy-secret"),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("downgrade to None/None with explicit username/password error = %v", err)
	}
	if !downgradedWithCreds.HasPassword || downgradedWithCreds.Username != "user1" || downgradedWithCreds.SecurityPolicy != "None" || downgradedWithCreds.SecurityMode != "None" {
		t.Fatalf("downgraded source with creds = %#v", downgradedWithCreds)
	}

	// Metadata-only update on None/None with username+password preserves stored credentials.
	renamedNone, err := runtime.UpdateSource(ctx, downgradedWithCreds.ID, downgradedWithCreds.Revision, api.SourceMutation{
		ID:             downgradedWithCreds.ID,
		GroupID:        downgradedWithCreds.GroupID,
		Name:           "Legacy None Renamed",
		Endpoint:       downgradedWithCreds.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "user1",
		Password:       nil,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("None/None metadata update error = %v", err)
	}
	if !renamedNone.HasPassword || renamedNone.Username != "user1" {
		t.Fatalf("renamed None/None source = %#v", renamedNone)
	}

	// Clearing credentials on None/None succeeds.
	downgraded, err := runtime.UpdateSource(ctx, renamedNone.ID, renamedNone.Revision, api.SourceMutation{
		ID:             renamedNone.ID,
		GroupID:        renamedNone.GroupID,
		Name:           renamedNone.Name,
		Endpoint:       renamedNone.Endpoint,
		SecurityPolicy: "None",
		SecurityMode:   "None",
		Username:       "",
		Password:       stringPtr(""),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("clear credentials on None/None error = %v", err)
	}
	if downgraded.HasPassword || downgraded.SecurityPolicy != "None" || downgraded.SecurityMode != "None" || downgraded.Username != "" {
		t.Fatalf("downgraded source = %#v", downgraded)
	}
	storedUser, storedPass, err = runtime.repo.SourceCredential(ctx, created.ID)
	if err != nil || storedUser != "" || storedPass != "" {
		t.Fatalf("stored credential after clear = %q/%q, err=%v", storedUser, storedPass, err)
	}

	// Switching a secure source to Anonymous under Basic256Sha256/SignAndEncrypt with clearPassword succeeds.
	resecured, err := runtime.UpdateSource(ctx, downgraded.ID, downgraded.Revision, api.SourceMutation{
		ID:             downgraded.ID,
		GroupID:        downgraded.GroupID,
		Name:           downgraded.Name,
		Endpoint:       downgraded.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "user1",
		Password:       stringPtr("secret-2"),
		Enabled:        true,
	})
	if err != nil || !resecured.HasPassword {
		t.Fatalf("re-secure source = %#v, err=%v", resecured, err)
	}
	secureAnon, err := runtime.UpdateSource(ctx, resecured.ID, resecured.Revision, api.SourceMutation{
		ID:             resecured.ID,
		GroupID:        resecured.GroupID,
		Name:           resecured.Name,
		Endpoint:       resecured.Endpoint,
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "",
		Password:       stringPtr(""),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("switch to secure anonymous error = %v", err)
	}
	if secureAnon.HasPassword || secureAnon.Username != "" || secureAnon.SecurityPolicy != "Basic256Sha256" || secureAnon.SecurityMode != "SignAndEncrypt" {
		t.Fatalf("secure anonymous source = %#v", secureAnon)
	}
}

func TestUpdateSourceAllowsUntouchedLegacyOrphanedPasswordAndRejectsNewOrphanedPassword(t *testing.T) {
	ctx := context.Background()
	repository, err := store.Open(ctx, ":memory:", store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	if _, err := repository.CreateGroup(ctx, domain.Group{ID: "line", Name: "Line"}); err != nil {
		t.Fatal(err)
	}
	legacyNone, err := repository.CreateSource(ctx, domain.Source{
		ID: "legacy-none", GroupID: "line", Name: "Legacy None",
		Endpoint: "opc.tcp://10.0.0.3:4841", SecurityPolicy: "None", SecurityMode: "None",
		Enabled: true, CatalogState: domain.CatalogReady,
	}, "orphaned-secret")
	if err != nil {
		t.Fatal(err)
	}
	legacySecure, err := repository.CreateSource(ctx, domain.Source{
		ID: "legacy-secure", GroupID: "line", Name: "Legacy Secure",
		Endpoint: "opc.tcp://10.0.0.4:4841", SecurityPolicy: "Basic256Sha256", SecurityMode: "SignAndEncrypt",
		Enabled: true, CatalogState: domain.CatalogReady,
	}, "orphaned-secret")
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewRuntime(ctx, repository, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Editing metadata on legacy SQLite rows with an untouched orphaned password (Password == nil) succeeds.
	renamedNone, err := runtime.UpdateSource(ctx, legacyNone.ID, legacyNone.Revision, api.SourceMutation{
		ID: legacyNone.ID, GroupID: legacyNone.GroupID, Name: "Renamed",
		Endpoint: legacyNone.Endpoint, SecurityPolicy: "None", SecurityMode: "None",
		Username: "", Password: nil, Enabled: true,
	})
	if err != nil || !renamedNone.HasPassword {
		t.Fatalf("rename legacy None with untouched orphaned password = %#v, err=%v", renamedNone, err)
	}

	// Explicitly setting a brand-new non-empty password with empty username is still rejected.
	_, err = runtime.UpdateSource(ctx, renamedNone.ID, renamedNone.Revision, api.SourceMutation{
		ID: renamedNone.ID, GroupID: renamedNone.GroupID, Name: "Renamed Again",
		Endpoint: renamedNone.Endpoint, SecurityPolicy: "None", SecurityMode: "None",
		Username: "", Password: stringPtr("brand-new-secret"), Enabled: true,
	})
	assertSourceFieldError(t, err, "password")

	cleanedNone, err := runtime.UpdateSource(ctx, renamedNone.ID, renamedNone.Revision, api.SourceMutation{
		ID: renamedNone.ID, GroupID: renamedNone.GroupID, Name: "Cleaned",
		Endpoint: renamedNone.Endpoint, SecurityPolicy: "None", SecurityMode: "None",
		Username: "", Password: stringPtr(""), Enabled: true,
	})
	if err != nil || cleanedNone.HasPassword {
		t.Fatalf("clean legacy None source = %#v, err=%v", cleanedNone, err)
	}

	// Same for Basic256Sha256 legacy row carrying an untouched orphaned password.
	renamedSecure, err := runtime.UpdateSource(ctx, legacySecure.ID, legacySecure.Revision, api.SourceMutation{
		ID: legacySecure.ID, GroupID: legacySecure.GroupID, Name: "Renamed",
		Endpoint: legacySecure.Endpoint, SecurityPolicy: "Basic256Sha256", SecurityMode: "SignAndEncrypt",
		Username: "", Password: nil, Enabled: true,
	})
	if err != nil || !renamedSecure.HasPassword {
		t.Fatalf("rename legacy secure with untouched orphaned password = %#v, err=%v", renamedSecure, err)
	}

	_, err = runtime.UpdateSource(ctx, renamedSecure.ID, renamedSecure.Revision, api.SourceMutation{
		ID: renamedSecure.ID, GroupID: renamedSecure.GroupID, Name: "Renamed Again",
		Endpoint: renamedSecure.Endpoint, SecurityPolicy: "Basic256Sha256", SecurityMode: "SignAndEncrypt",
		Username: "", Password: stringPtr("brand-new-secret"), Enabled: true,
	})
	assertSourceFieldError(t, err, "password")

	cleanedSecure, err := runtime.UpdateSource(ctx, renamedSecure.ID, renamedSecure.Revision, api.SourceMutation{
		ID: renamedSecure.ID, GroupID: renamedSecure.GroupID, Name: "Cleaned",
		Endpoint: renamedSecure.Endpoint, SecurityPolicy: "Basic256Sha256", SecurityMode: "SignAndEncrypt",
		Username: "", Password: stringPtr(""), Enabled: true,
	})
	if err != nil || cleanedSecure.HasPassword {
		t.Fatalf("clean legacy secure source = %#v, err=%v", cleanedSecure, err)
	}
}

func TestProbeSourceDraftValidationAndSavedPasswordRules(t *testing.T) {
	ctx := context.Background()
	repository, err := store.Open(ctx, ":memory:", store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	if _, err := repository.CreateGroup(ctx, domain.Group{ID: "line", Name: "Line"}); err != nil {
		t.Fatal(err)
	}
	legacyOrphan, err := repository.CreateSource(ctx, domain.Source{
		ID: "legacy-orphan", GroupID: "line", Name: "Legacy Orphan",
		Endpoint: "opc.tcp://10.0.0.3:4841", SecurityPolicy: "None", SecurityMode: "None",
		Enabled: true, CatalogState: domain.CatalogReady,
	}, "orphaned-secret")
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewRuntime(ctx, repository, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	secure, err := runtime.CreateSource(ctx, api.SourceMutation{
		ID:             "source-secure",
		GroupID:        "line",
		Name:           "Secure Source",
		Endpoint:       "opc.tcp://10.0.0.2:4841",
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "user1",
		Password:       stringPtr("secret"),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateSource() error = %v", err)
	}

	rejected := []struct {
		name      string
		req       api.SourceProbeDraftRequest
		wantField string
	}{
		{
			name: "unsaved_none_orphaned_password",
			req: api.SourceProbeDraftRequest{
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Password:       stringPtr("pwd"),
			},
			wantField: "password",
		},
		{
			name: "unsaved_secure_orphaned_password",
			req: api.SourceProbeDraftRequest{
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "",
				Password:       stringPtr("pwd"),
			},
			wantField: "password",
		},
		{
			name: "unsaved_secure_whitespace_username_orphaned_password",
			req: api.SourceProbeDraftRequest{
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "   ",
				Password:       stringPtr("pwd"),
			},
			wantField: "password",
		},
		{
			name: "unsaved_basic256sha256_none_mode",
			req: api.SourceProbeDraftRequest{
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "None",
			},
			wantField: "security",
		},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := runtime.ProbeSourceDraft(ctx, tc.req)
			assertSourceFieldError(t, err, tc.wantField)
		})
	}

	// All backwards-compatible probe drafts pass validation and reach OPC endpoint discovery
	// without blocking with 422 (canceled ctx prevents live network dial).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	allowedDrafts := []struct {
		name string
		req  api.SourceProbeDraftRequest
	}{
		{
			name: "unsaved_none_with_username_and_password",
			req: api.SourceProbeDraftRequest{
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "user1",
				Password:       stringPtr("pwd"),
			},
		},
		{
			name: "edit_downgrade_to_none_falls_back_to_empty_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "user1",
				Password:       nil,
			},
		},
		{
			name: "edit_downgrade_to_none_anonymous_falls_back_to_empty_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "",
				Password:       nil,
			},
		},
		{
			name: "edit_downgrade_to_none_with_cleared_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "",
				Password:       stringPtr(""),
			},
		},
		{
			name: "edit_change_endpoint_falls_back_to_empty_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       "opc.tcp://10.0.0.9:4841",
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "user1",
				Password:       nil,
			},
		},
		{
			name: "edit_change_username_falls_back_to_empty_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "user2",
				Password:       nil,
			},
		},
		{
			name: "edit_legacy_orphaned_password_untouched",
			req: api.SourceProbeDraftRequest{
				SourceID:       legacyOrphan.ID,
				Endpoint:       legacyOrphan.Endpoint,
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "",
				Password:       nil,
			},
		},
	}
	for _, tc := range allowedDrafts {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			result, err := runtime.ProbeSourceDraft(canceledCtx, tc.req)
			if err != nil {
				t.Fatalf("ProbeSourceDraft(%s) returned unexpected error = %v", tc.name, err)
			}
			if result.OK || len(result.Stages) == 0 || result.Stages[0].Name != "DiscoverEndpoints" {
				t.Fatalf("ProbeSourceDraft(%s) result = %#v, want DiscoverEndpoints stage", tc.name, result)
			}
		})
	}

	// Edit probe changing endpoint or clearing username on Basic256Sha256 also must not return 422.
	for _, tc := range []struct {
		name string
		req  api.SourceProbeDraftRequest
	}{
		{
			name: "secure_change_endpoint_nil_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       "opc.tcp://10.0.0.9:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "user1",
				Password:       nil,
			},
		},
		{
			name: "secure_clear_username_nil_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "",
				Password:       nil,
			},
		},
		{
			name: "secure_same_target_reuses_saved_password",
			req: api.SourceProbeDraftRequest{
				SourceID:       secure.ID,
				Endpoint:       secure.Endpoint,
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "user1",
				Password:       nil,
			},
		},
	} {
		t.Run("not_invalid_"+tc.name, func(t *testing.T) {
			_, err := runtime.ProbeSourceDraft(ctx, tc.req)
			if errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("ProbeSourceDraft(%s) was rejected as invalid: %v", tc.name, err)
			}
		})
	}
}

func TestConfigurationImportValidatesSourceSecurityAndCredentials(t *testing.T) {
	ctx := context.Background()
	repository, err := store.Open(ctx, ":memory:", store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	runtime, err := NewRuntime(ctx, repository, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid security combinations remain rejected.
	_, err = runtime.ImportConfiguration(ctx, api.ConfigurationImportRequest{
		DryRun: true,
		Document: api.ConfigurationDocument{
			SchemaVersion: 2,
			Groups:        []api.GroupMutation{{ID: "line", Name: "Line"}},
			Sources: []api.ExportSource{{
				ID:             "bad-security",
				GroupID:        "line",
				Name:           "Bad Security",
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "None",
				Username:       "user1",
				Enabled:        true,
			}},
		},
	})
	assertSourceFieldError(t, err, "security")

	// Legacy None/None sources with username remain importable.
	nonePreflight, err := runtime.ImportConfiguration(ctx, api.ConfigurationImportRequest{
		DryRun: true,
		Document: api.ConfigurationDocument{
			SchemaVersion: 2,
			Groups:        []api.GroupMutation{{ID: "line", Name: "Line"}},
			Sources: []api.ExportSource{{
				ID:             "none-import",
				GroupID:        "line",
				Name:           "Legacy None Import",
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "None",
				SecurityMode:   "None",
				Username:       "user1",
				Enabled:        true,
			}},
		},
	})
	if err != nil {
		t.Fatalf("ImportConfiguration(None/None with username) error = %v", err)
	}
	if !nonePreflight.DryRun || nonePreflight.CreatedSources != 1 || len(nonePreflight.Warnings) == 0 {
		t.Fatalf("nonePreflight = %#v", nonePreflight)
	}

	preflight, err := runtime.ImportConfiguration(ctx, api.ConfigurationImportRequest{
		DryRun: true,
		Document: api.ConfigurationDocument{
			SchemaVersion: 2,
			Groups:        []api.GroupMutation{{ID: "line", Name: "Line"}},
			Sources: []api.ExportSource{{
				ID:             "secure-import",
				GroupID:        "line",
				Name:           "Secure Import",
				Endpoint:       "opc.tcp://10.0.0.2:4841",
				SecurityPolicy: "Basic256Sha256",
				SecurityMode:   "SignAndEncrypt",
				Username:       "user1",
				Enabled:        true,
			}},
		},
	})
	if err != nil {
		t.Fatalf("ImportConfiguration(secure with username) error = %v", err)
	}
	if !preflight.DryRun || preflight.CreatedSources != 1 || len(preflight.Warnings) == 0 {
		t.Fatalf("preflight = %#v", preflight)
	}
}
