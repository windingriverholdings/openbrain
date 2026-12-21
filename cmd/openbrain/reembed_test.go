package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReembedArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    reembedOpts
		wantErr string
	}{
		{args: nil, want: reembedOpts{}},
		{args: []string{"--all"}, want: reembedOpts{all: true}},
		{args: []string{"--all", "--yes"}, want: reembedOpts{all: true, yes: true}},
		{args: []string{"--yes", "--all"}, want: reembedOpts{all: true, yes: true}},
		{args: []string{"-all"}, wantErr: `unknown argument "-all"`},
		{args: []string{"--al"}, wantErr: `unknown argument "--al"`},
		{args: []string{"all"}, wantErr: `unknown argument "all"`},
		{args: []string{"--all", "extra"}, wantErr: `unknown argument "extra"`},
		{args: []string{"--yes"}, wantErr: "--yes only applies to --all"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got, err := parseReembedArgs(tc.args)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCheckReembedScope(t *testing.T) {
	assert.NoError(t, checkReembedScope(false, "nomic-embed-text", 768, "nomic-embed-text", 768),
		"same model: NULL-only re-embed is safe")
	assert.NoError(t, checkReembedScope(true, "old-model", 768, "nomic-embed-text", 768),
		"--all rebuilds every vector, so a model change is fine")

	err := checkReembedScope(false, "old-model", 768, "nomic-embed-text", 768)
	assert.ErrorContains(t, err, "reembed --all", "same-dimension model swap needs --all")
	assert.ErrorContains(t, err, "old-model/768")

	assert.Error(t, checkReembedScope(false, "nomic-embed-text", 384, "nomic-embed-text", 768),
		"dimension change needs --all")
}

func TestConfirmReembedAll(t *testing.T) {
	for in, want := range map[string]bool{
		"y\n": true, "yes\n": true, "Y\n": true, " YES \n": true, "y": true,
		"\n": false, "n\n": false, "no\n": false, "yep\n": false, "": false,
	} {
		var out bytes.Buffer
		assert.Equal(t, want, confirmReembedAll(strings.NewReader(in), &out), "input %q", in)
		assert.Contains(t, out.String(), "[y/N]")
	}
}
