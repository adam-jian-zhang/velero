package config

import (
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/velero-io/velero/internal/ownerref"
)

func TestGetDefaultConfig(t *testing.T) {
	config := GetDefaultConfig()
	assert.Equal(t, 1, config.ItemBlockWorkerCount)
	assert.Equal(t, 10*time.Minute, config.DefaultBackupCSISnapshotTimeout)
	assert.Equal(t, 30*time.Minute, config.DefaultRestoreCSISnapshotTimeout)
	assert.Equal(t, 10*time.Minute, config.OwnerRefRelinkTimeout)
	assert.Equal(t, ownerref.DefaultRelinkTimeout, config.OwnerRefRelinkTimeout)
}

func TestOwnerRefRelinkTimeoutFlag(t *testing.T) {
	for _, tc := range []struct {
		name             string
		args             []string
		relink, resource time.Duration
		invalid          bool
	}{
		{name: "defaults", relink: 10 * time.Minute, resource: 10 * time.Minute},
		{name: "generic timeout only", args: []string{"--resource-timeout=2h"}, relink: 10 * time.Minute, resource: 2 * time.Hour},
		{name: "dedicated timeout only", args: []string{"--owner-ref-relink-timeout=30m"}, relink: 30 * time.Minute, resource: 10 * time.Minute},
		{name: "both independent", args: []string{"--owner-ref-relink-timeout=45m", "--resource-timeout=2s"}, relink: 45 * time.Minute, resource: 2 * time.Second},
		{name: "malformed", args: []string{"--owner-ref-relink-timeout=invalid"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := GetDefaultConfig()
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			config.BindFlags(flags)
			err := flags.Parse(tc.args)
			if tc.invalid {
				require.ErrorContains(t, err, `invalid argument "invalid" for "--owner-ref-relink-timeout" flag`)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.relink, config.OwnerRefRelinkTimeout)
			assert.Equal(t, tc.resource, config.ResourceTimeout)
		})
	}
}

func TestBindFlags(t *testing.T) {
	config := GetDefaultConfig()
	config.BindFlags(pflag.CommandLine)
	assert.Equal(t, 1, config.ItemBlockWorkerCount)
}

func TestGlobalBackupVolumePoliciesConfigMapFlag(t *testing.T) {
	config := GetDefaultConfig()
	// Opt-in: defaults to empty.
	assert.Empty(t, config.GlobalBackupVolumePoliciesConfigMap)

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	config.BindFlags(flags)
	require.NoError(t, flags.Parse([]string{"--global-backup-volume-policies-configmap", "global-volume-policy"}))
	assert.Equal(t, "global-volume-policy", config.GlobalBackupVolumePoliciesConfigMap)
}

func TestOwnerRefBaselineFlag(t *testing.T) {
	for _, name := range []string{"", "custom-ownerrefs"} {
		t.Run("baseline="+name, func(t *testing.T) {
			cfg := GetDefaultConfig()
			require.Empty(t, cfg.OwnerRefConfigMap)
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			cfg.BindFlags(flags)
			args := []string{}
			if name != "" {
				args = append(args, "--owner-ref-configmap", name)
			}
			require.NoError(t, flags.Parse(args))
			assert.Equal(t, name, cfg.OwnerRefConfigMap)
			assert.Equal(t, ownerref.DefaultRelinkTimeout, cfg.OwnerRefRelinkTimeout)
		})
	}
}
