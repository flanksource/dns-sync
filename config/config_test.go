package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad(t *testing.T) {
	const zone = "zones: [{name: example.com, owner: me, source: {file: {path: z}}, targets: [{cloudflare: {base_url: https://gw.example.com, api_token: {valueFrom: {secretKeyRef: {name: cf, key: token}}}}}]}]\n"
	load := func(content string) (*Config, error) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return Load(path)
	}

	cfg, err := load("sync: {dry_run: true, max_deletes: 0}\n" + zone)
	require.NoError(t, err)
	assert.True(t, cfg.Sync.DryRun)
	assert.Equal(t, 0, cfg.Sync.DeleteLimit(), "0 must not fall back to the default")
	cloudflare := cfg.Zones[0].Targets[0].Cloudflare
	assert.Equal(t, "https://gw.example.com", cloudflare.BaseURL)
	assert.Equal(t, "cf", cloudflare.APIToken.ValueFrom.SecretKeyRef.Name)

	cfg, err = load(zone)
	require.NoError(t, err)
	assert.Equal(t, 5, cfg.Sync.DeleteLimit())

	for content, message := range map[string]string{
		"zones: [{name: example.com, targets: [{aws: {}}]}]": "owner is required for the AWS target",
		"zones: [{name: example.com, owner: 'a,b'}]":         "may only contain",
		"zones: [{targets: [{file: {path: x}}]}]":            "name is required",
		"sync: {max_deletes: -1}":                            "must not be negative",
	} {
		_, err := load(content)
		assert.ErrorContains(t, err, message)
	}
}

func TestLoadExample(t *testing.T) {
	_, err := Load("../config.yaml.example")
	require.NoError(t, err)
}
