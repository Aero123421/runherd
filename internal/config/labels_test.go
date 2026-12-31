package config

import (
	"strings"
	"testing"
)

func TestBlankMachineLabelsRejected(t *testing.T) {
	for name, tt := range map[string]struct{ yaml, want string }{
		"warm empty value":       {"warm: {runherd-linux: {count: 1, machines: {gpu: ''}}}\n", "warm.runherd-linux.machines.gpu: label value must not be empty"},
		"warm null value":        {"warm: {runherd-linux: {count: 1, machines: {gpu: null}}}\n", "warm.runherd-linux.machines.gpu: label value must not be empty"},
		"github empty key":       {"github: [{name: a, machines: {'': web}}]\n", "github[0].machines: label key must not be empty"},
		"github empty value":     {"github: [{name: a, machines: {gpu: ''}}]\n", "github[0].machines.gpu: label value must not be empty"},
		"gitlab empty key":       {"gitlab: {machines: {'': web}}\n", "gitlab.machines: label key must not be empty"},
		"gitlab empty value":     {"gitlab: {machines: {gpu: ''}}\n", "gitlab.machines.gpu: label value must not be empty"},
		"image builder blank":    {"images: {linux-x64: {builders: {gpu: ''}}}\n", "images.linux-x64.builders.gpu: label value must not be empty"},
		"image builder blankKey": {"images: {linux-x64: {builders: {'': web}}}\n", "images.linux-x64.builders: label key must not be empty"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}
