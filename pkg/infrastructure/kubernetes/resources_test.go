package kubernetes

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/nais/bifrost/pkg/domain/unleash"
	fqdn "github.com/nais/fqdn-policy/api/v1alpha3"
	unleashv1 "github.com/nais/unleasherator/api/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func tunedInstance(t *testing.T) (*unleashv1.Unleash, *unleash.Config) {
	t.Helper()
	cfg := testIntentConfig()
	live := BuildUnleashCRD(repoTestConfig(), cfg)
	live.Spec.Size = 4
	live.Spec.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("768Mi")
	live.Spec.Resources.Requests[corev1.ResourceEphemeralStorage] = resource.MustParse("2Gi")
	live.Spec.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("2")
	live.Spec.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	live.Spec.ExtraContainers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("333Mi")
	live.Spec.ExtraContainers[0].Args = append(live.Spec.ExtraContainers[0].Args, "--private-ip")
	return &live, cfg
}

func TestResourceProfilesOnlyOwnThreeResourceKeys(t *testing.T) {
	for _, profile := range []string{"small", "medium", "large"} {
		t.Run(profile, func(t *testing.T) {
			live, cfg := tunedInstance(t)
			cfg.ResourceProfile = profile
			desired := BuildUnleashCRD(repoTestConfig(), cfg)
			proxy := desired.Spec.ExtraContainers[0].DeepCopy()
			require.NoError(t, MergeResourceOwnership(live, &desired, profile, true))
			assert.True(t, unleash.ResourcesMatchProfile(desired.Spec.Resources, profile))
			assert.Equal(t, live.Spec.Resources.Limits[corev1.ResourceCPU], desired.Spec.Resources.Limits[corev1.ResourceCPU])
			assert.Equal(t, live.Spec.Resources.Requests[corev1.ResourceEphemeralStorage], desired.Spec.Resources.Requests[corev1.ResourceEphemeralStorage])
			assert.Equal(t, live.Spec.Size, desired.Spec.Size)
			proxy.Resources = live.Spec.ExtraContainers[0].Resources
			assert.Equal(t, *proxy, desired.Spec.ExtraContainers[0])
			assert.Equal(t, resource.MustParse("768Mi"), live.Spec.Resources.Requests[corev1.ResourceMemory], "merge must not alias its input")
		})
	}
}

func TestSidecarResourcesFollowNamesNotPositions(t *testing.T) {
	live, cfg := tunedInstance(t)
	live.Spec.ExtraContainers = append([]corev1.Container{{Name: "unknown", Image: "unmanaged"}}, live.Spec.ExtraContainers...)
	desired := BuildUnleashCRD(repoTestConfig(), cfg)
	desired.Spec.ExtraContainers = append(desired.Spec.ExtraContainers, corev1.Container{Name: "new", Image: "managed"})
	require.NoError(t, MergeResourceOwnership(live, &desired, "", false))
	require.Len(t, desired.Spec.ExtraContainers, 2, "unknown live sidecars must not be adopted")
	assert.Equal(t, "sql-proxy", desired.Spec.ExtraContainers[0].Name)
	assert.Equal(t, live.Spec.ExtraContainers[1].Resources, desired.Spec.ExtraContainers[0].Resources)
	assert.Equal(t, "new", desired.Spec.ExtraContainers[1].Name)
	desired.Spec.ExtraContainers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
	assert.Equal(t, resource.MustParse("333Mi"), live.Spec.ExtraContainers[1].Resources.Limits[corev1.ResourceMemory], "sidecar resources must not alias live maps")
}

func TestProfileRepositoryWritesPreserveLiveTuningAndIntent(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmtBool(explicit)+"/enabled="+fmtBool(enabled), func(t *testing.T) {
				ctx := context.Background()
				live, cfg := tunedInstance(t)
				if explicit {
					cfg.ResourceProfile = "large"
					raw, err := MarshalIntent(cfg)
					require.NoError(t, err)
					live.Annotations[AnnotationDesiredState] = raw
				}
				client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live, &fqdn.FQDNNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: live.Name + "-fqdn", Namespace: live.Namespace}}).Build()
				settings := repoTestConfig()
				settings.Unleash.ResourceProfilesEnabled = enabled
				logger := logrus.New()
				logger.SetOutput(io.Discard)
				repo := NewUnleashRepository(client, settings, logger)
				next := *cfg
				next.ResourceProfile = "" // unrelated writer knows nothing about profiles
				next.LogLevel = "debug"
				require.NoError(t, repo.Update(ctx, &next, unleash.UpdateOptions{}))
				after, err := repo.GetCRD(ctx, live.Name)
				require.NoError(t, err)
				want := BuildUnleashCRD(settings, &next)
				require.NoError(t, MergeResourceOwnership(live, &want, cfg.ResourceProfile, enabled))
				assert.Equal(t, want.Spec, after.Spec)
				intent, err := UnmarshalIntent(after.Annotations[AnnotationDesiredState])
				require.NoError(t, err)
				assert.Equal(t, cfg.ResourceProfile, intent.ResourceProfile)
			})
		}
	}
}

func fmtBool(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func TestProfileOnlyUpdatePreservesWholeSpecAndConflicts(t *testing.T) {
	ctx := context.Background()
	live, cfg := tunedInstance(t)
	live.Spec.WebIngress.Host = "manually-tuned.example"
	client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live).Build()
	settings := repoTestConfig()
	settings.Unleash.ResourceProfilesEnabled = true
	repo := NewUnleashRepository(client, settings, logrus.New())
	read, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	cfg.ResourceProfile = "medium"
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{ExpectedResourceVersion: read.ResourceVersion, ProfileOnly: true}))
	after, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	want := live.DeepCopy()
	require.NoError(t, MergeResourceOwnership(live, want, "medium", true))
	assert.Equal(t, want.Spec, after.Spec, "only three resource keys may change")
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{ExpectedResourceVersion: after.ResourceVersion, ProfileOnly: true}))
	reselected, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	assert.Equal(t, after.Spec, reselected.Spec, "explicit same-profile reselection must also preserve the full unrelated spec")
	cfg.ResourceProfile = "large"
	err = repo.Update(ctx, cfg, unleash.UpdateOptions{ExpectedResourceVersion: read.ResourceVersion, ProfileOnly: true})
	require.True(t, apierrors.IsConflict(err), "%v", err)
	unchanged, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	assert.Equal(t, reselected, unchanged)
}

func TestOrdinaryNoopUpdateStillRendersAndRefreshesPolicy(t *testing.T) {
	ctx := context.Background()
	live, cfg := tunedInstance(t)
	live.Spec.ExtraContainers[0].Image = "proxy:old"
	cfg.FederationNonce = ""
	cfg.ResourceProfile = "small"
	raw, err := MarshalIntent(cfg)
	require.NoError(t, err)
	live.Annotations[AnnotationDesiredState] = raw
	policy := &fqdn.FQDNNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: live.Name + "-fqdn", Namespace: live.Namespace}}
	c := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live, policy).Build()
	settings := repoTestConfig()
	settings.CloudConnectorProxy = "proxy:new"
	repo := NewUnleashRepository(c, settings, logrus.New())
	read, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	// Ordinary HTTP updates may carry the live nonce from readback.
	cfg.FederationNonce = live.Spec.Federation.SecretNonce
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{ExpectedResourceVersion: read.ResourceVersion}))
	after, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	assert.Equal(t, settings.CloudConnectorProxy, after.Spec.ExtraContainers[0].Image)
	assert.Equal(t, live.Spec.ExtraContainers[0].Resources, after.Spec.ExtraContainers[0].Resources)
	assert.Equal(t, live.Spec.Federation.SecretNonce, after.Spec.Federation.SecretNonce)
	assert.Equal(t, raw, after.Annotations[AnnotationDesiredState], "ordinary writes must not adopt a readback nonce into intent")
	updatedPolicy := &fqdn.FQDNNetworkPolicy{}
	require.NoError(t, c.Get(ctx, ctrl.ObjectKeyFromObject(policy), updatedPolicy))
	assert.NotEmpty(t, updatedPolicy.Spec.Egress, "an unchanged config still refreshes managed network policy")

	before := after.DeepCopy()
	cfg.LogLevel = "debug"
	err = repo.Update(ctx, cfg, unleash.UpdateOptions{ProfileOnly: true})
	require.Error(t, err, "profile-only option must reject other intent changes")
	unchanged, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	assert.Equal(t, before, unchanged)
}

func TestProfileSelectionRejectsRetainedLimitsBeforeAnyWrite(t *testing.T) {
	ctx := context.Background()
	live, cfg := tunedInstance(t)
	live.Spec.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("25m")
	live.Spec.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("50m")
	c := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live).Build()
	settings := repoTestConfig()
	settings.Unleash.ResourceProfilesEnabled = true
	repo := NewUnleashRepository(c, settings, logrus.New())
	before, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	cfg.ResourceProfile = "medium"
	for _, only := range []bool{false, true} {
		require.ErrorIs(t, repo.Update(ctx, cfg, unleash.UpdateOptions{ProfileOnly: only}), unleash.ErrIncompatibleResources)
		after, err := repo.GetCRD(ctx, live.Name)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		var policies fqdn.FQDNNetworkPolicyList
		require.NoError(t, c.List(ctx, &policies))
		assert.Empty(t, policies.Items, "even general updates must validate before network-policy writes")
	}
}

func TestIntentProfileCompatibilityAndBytes(t *testing.T) {
	for _, version := range []int{0, 1, 2} {
		cfg := testIntentConfig()
		bytes, err := json.Marshal(cfg)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(bytes, &fields))
		if version != 0 {
			fields["schemaVersion"] = version
		}
		bytes, err = json.MarshalIndent(fields, "", "  ")
		require.NoError(t, err)
		raw := string(bytes)
		parsed, err := UnmarshalIntent(raw)
		require.NoError(t, err)
		assert.Empty(t, parsed.ResourceProfile)
		rendered := BuildUnleashCRD(repoTestConfig(), parsed)
		live := rendered.DeepCopy()
		live.Annotations[AnnotationDesiredState] = raw
		ApplyManagedMetadata(live, &rendered)
		assert.Equal(t, raw, live.Annotations[AnnotationDesiredState])
	}
	for _, raw := range []string{`null`, `{`, `{"schemaVersion":null}`, `{"schemaVersion":99}`, `{"schemaVersion":2,"ResourceProfile":null}`, `{"schemaVersion":2,"ResourceProfile":"medium","ResourceProfile":null}`, `{"schemaVersion":2,"ResourceProfile":""}`, `{"schemaVersion":2,"ResourceProfile":"huge"}`, `{"schemaVersion":1,"ResourceProfile":"small"}`, `{"schemaVersion":2,"resourceprofile":"small"}`, `{"SchemaVersion":2}`, `{"schemaVersion":3,"unknown":true}`} {
		_, err := UnmarshalIntent(raw)
		require.Error(t, err, raw)
	}
}

func TestDisabledAndInvalidProfileSelectionMakesNoWrite(t *testing.T) {
	for _, profile := range []string{"medium", "invalid"} {
		live, cfg := tunedInstance(t)
		client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live).Build()
		repo := NewUnleashRepository(client, repoTestConfig(), logrus.New())
		before, err := repo.GetCRD(context.Background(), live.Name)
		require.NoError(t, err)
		cfg.ResourceProfile = profile
		require.Error(t, repo.Update(context.Background(), cfg, unleash.UpdateOptions{}))
		after, err := repo.GetCRD(context.Background(), live.Name)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		var list unleashv1.UnleashList
		require.NoError(t, client.List(context.Background(), &list, ctrl.InNamespace(live.Namespace)))
		assert.Len(t, list.Items, 1)
	}
}

// readIntentBeforeProfiles is the desired-state reader and writer released
// before resource profiles, frozen here: a rollback runs this code. It returns
// what that build would write back.
func readIntentBeforeProfiles(t *testing.T, raw string) string {
	t.Helper()
	var intent struct {
		SchemaVersion             int    `json:"schemaVersion"`
		Name                      string `json:"Name"`
		CustomVersion             string `json:"CustomVersion"`
		ReleaseChannelName        string `json:"ReleaseChannelName"`
		EnableFederation          bool   `json:"EnableFederation"`
		FederationNonce           string `json:"FederationNonce"`
		AllowedTeams              string `json:"AllowedTeams"`
		AllowedNamespaces         string `json:"AllowedNamespaces"`
		AllowedClusters           string `json:"AllowedClusters"`
		LogLevel                  string `json:"LogLevel"`
		DatabasePoolMax           int    `json:"DatabasePoolMax"`
		DatabasePoolIdleTimeoutMs int    `json:"DatabasePoolIdleTimeoutMs"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &intent))
	require.Equal(t, 1, intent.SchemaVersion, "older builds refuse every other version")
	rewritten, err := json.Marshal(intent)
	require.NoError(t, err)
	return string(rewritten)
}

func TestDisabledProfilesKeepIntentReadableByOlderBuilds(t *testing.T) {
	ctx := context.Background()
	settings := repoTestConfig()
	client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).Build()
	repo := NewUnleashRepository(client, settings, logrus.New())
	cfg := testIntentConfig()

	require.NoError(t, repo.Create(ctx, cfg))
	created, err := repo.GetCRD(ctx, cfg.Name)
	require.NoError(t, err)
	raw := created.Annotations[AnnotationDesiredState]
	assert.Equal(t, readIntentBeforeProfiles(t, raw), raw)
	assert.Equal(t, unleash.ProfileResources("small"), created.Spec.Resources)

	cfg.LogLevel = "debug"
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{}))
	updated, err := repo.GetCRD(ctx, cfg.Name)
	require.NoError(t, err)
	raw = updated.Annotations[AnnotationDesiredState]
	assert.Equal(t, readIntentBeforeProfiles(t, raw), raw)
	assert.Contains(t, raw, `"LogLevel":"debug"`)

	// Enabling the feature later must treat the instance as legacy.
	updated.Spec.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	require.NoError(t, client.Update(ctx, updated))
	settings.Unleash.ResourceProfilesEnabled = true
	cfg.LogLevel = "warn"
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{}))
	enabled, err := repo.GetCRD(ctx, cfg.Name)
	require.NoError(t, err)
	assert.Equal(t, updated.Spec.Resources, enabled.Spec.Resources, "live tuning must survive")
	intent, err := UnmarshalIntent(enabled.Annotations[AnnotationDesiredState])
	require.NoError(t, err)
	assert.Empty(t, intent.ResourceProfile)
}

func TestUnmarshalIntentIgnoresUnknownKeys(t *testing.T) {
	for _, profile := range []string{"", "medium"} {
		cfg := testIntentConfig()
		cfg.ResourceProfile = profile
		raw, err := MarshalIntent(cfg)
		require.NoError(t, err)
		parsed, err := UnmarshalIntent(strings.Replace(raw, "{", `{"retired":{"a":1},`, 1))
		require.NoError(t, err)
		assert.Equal(t, cfg, parsed)
	}
}

func TestEnabledCreatePersistsExplicitProfileIncludingDefault(t *testing.T) {
	for _, profile := range []string{"", "small", "medium", "large"} {
		client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).Build()
		settings := repoTestConfig()
		settings.Unleash.ResourceProfilesEnabled = true
		repo := NewUnleashRepository(client, settings, logrus.New())
		cfg := testIntentConfig()
		cfg.ResourceProfile = profile
		require.NoError(t, repo.Create(context.Background(), cfg))
		crd, err := repo.GetCRD(context.Background(), cfg.Name)
		require.NoError(t, err)
		intent, err := UnmarshalIntent(crd.Annotations[AnnotationDesiredState])
		require.NoError(t, err)
		assert.Equal(t, unleash.EffectiveResourceProfile(profile), intent.ResourceProfile)
		assert.Equal(t, unleash.ProfileResources(profile), crd.Spec.Resources)
		assert.Equal(t, profile, cfg.ResourceProfile, "create must not mutate caller intent")
	}
}

func TestVersionChannelChangesRetainResourceOwnershipWhenDisabled(t *testing.T) {
	for _, profile := range []string{"", "large"} {
		live, cfg := tunedInstance(t)
		cfg.ResourceProfile = profile
		raw, err := MarshalIntent(cfg)
		require.NoError(t, err)
		live.Annotations[AnnotationDesiredState] = raw
		client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live, &fqdn.FQDNNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: live.Name + "-fqdn", Namespace: live.Namespace}}).Build()
		repo := NewUnleashRepository(client, repoTestConfig(), logrus.New())
		for _, channel := range []string{"stable-v6", "stable-v7"} {
			cfg.CustomVersion = ""
			cfg.ReleaseChannelName = channel
			require.NoError(t, repo.Update(context.Background(), cfg, unleash.UpdateOptions{}))
			after, err := repo.GetCRD(context.Background(), live.Name)
			require.NoError(t, err)
			assert.Equal(t, live.Spec.Resources, after.Spec.Resources)
			assert.Equal(t, live.Spec.ExtraContainers[0].Resources, after.Spec.ExtraContainers[0].Resources)
			assert.Equal(t, BuildUnleashCRD(repoTestConfig(), cfg).Spec.ExtraContainers[0].Args, after.Spec.ExtraContainers[0].Args)
			assert.Equal(t, live.Spec.Size, after.Spec.Size)
			assert.Equal(t, live.Spec.Database, after.Spec.Database, "database and credential references must not change")
			intent, err := UnmarshalIntent(after.Annotations[AnnotationDesiredState])
			require.NoError(t, err)
			assert.Equal(t, profile, intent.ResourceProfile)
			assert.Equal(t, channel, intent.ReleaseChannelName)
		}
		require.NoError(t, repo.Delete(context.Background(), cfg.Name))
		_, err = repo.GetCRD(context.Background(), cfg.Name)
		assert.True(t, apierrors.IsNotFound(err), "disabled feature must not block lifecycle deletion")
	}
}

func TestProfileUpdateRefusesMalformedRecordedIntentWithoutWrites(t *testing.T) {
	for _, raw := range []string{"", `null`, `{`, `{"schemaVersion":99}`, `{"schemaVersion":2,"ResourceProfile":null}`} {
		live, cfg := tunedInstance(t)
		live.Annotations[AnnotationDesiredState] = raw
		client := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live).Build()
		settings := repoTestConfig()
		settings.Unleash.ResourceProfilesEnabled = true
		repo := NewUnleashRepository(client, settings, logrus.New())
		before, err := repo.GetCRD(context.Background(), live.Name)
		require.NoError(t, err)
		cfg.ResourceProfile = "medium"
		require.Error(t, repo.Update(context.Background(), cfg, unleash.UpdateOptions{}))
		after, err := repo.GetCRD(context.Background(), live.Name)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
}

func TestUpdateRepairsOutOfRangeLiveValuesWithoutRecordedIntent(t *testing.T) {
	ctx := context.Background()
	for name, bad := range map[string]corev1.EnvVar{
		"pool size": {Name: "DATABASE_POOL_MAX", Value: "20"},
		"log level": {Name: "LOG_LEVEL", Value: "trace"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testIntentConfig()
			want := BuildUnleashCRD(repoTestConfig(), cfg)
			live := want.DeepCopy()
			delete(live.Annotations, AnnotationDesiredState)
			for i := range live.Spec.ExtraEnvVars {
				if live.Spec.ExtraEnvVars[i].Name == bad.Name {
					live.Spec.ExtraEnvVars[i] = bad
				}
			}
			require.Contains(t, live.Spec.ExtraEnvVars, bad)
			policy := &fqdn.FQDNNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: live.Name + "-fqdn", Namespace: live.Namespace}}
			c := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live, policy).Build()
			repo := NewUnleashRepository(c, repoTestConfig(), logrus.New())
			require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{}))
			after, err := repo.GetCRD(ctx, live.Name)
			require.NoError(t, err)
			assert.Equal(t, want.Spec.ExtraEnvVars, after.Spec.ExtraEnvVars)
			assert.Equal(t, want.Annotations[AnnotationDesiredState], after.Annotations[AnnotationDesiredState])
		})
	}
}

func TestProfileOnlyUpdateKeepsZeroValuesTheCRDDefaults(t *testing.T) {
	ctx := context.Background()
	live, cfg := tunedInstance(t)
	live.Spec.Size = 0
	live.Spec.Prometheus.Enabled = false
	c := fake.NewClientBuilder().WithScheme(repoTestScheme(t)).WithObjects(live).WithInterceptorFuncs(interceptor.Funcs{
		// The fake client has no CRD defaulting: a full update omits these zero
		// values, and the API server fills in 1 and true.
		Update: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, opts ...ctrl.UpdateOption) error {
			crd := obj.(*unleashv1.Unleash)
			crd.Spec.Size = max(crd.Spec.Size, 1)
			crd.Spec.Prometheus.Enabled = true
			return c.Update(ctx, crd, opts...)
		},
	}).Build()
	settings := repoTestConfig()
	settings.Unleash.ResourceProfilesEnabled = true
	repo := NewUnleashRepository(c, settings, logrus.New())
	cfg.ResourceProfile = "medium"
	require.NoError(t, repo.Update(ctx, cfg, unleash.UpdateOptions{ProfileOnly: true}))
	after, err := repo.GetCRD(ctx, live.Name)
	require.NoError(t, err)
	assert.True(t, unleash.ResourcesMatchProfile(after.Spec.Resources, "medium"))
	assert.Zero(t, after.Spec.Size)
	assert.False(t, after.Spec.Prometheus.Enabled)
}
