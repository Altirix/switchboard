package services_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/services"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
)

func TestOneServicesServeEveryKindAndThePortal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + dir + `","samples":{"maxFile":100,"quota":1000},
		"kinds":{"re":{"capabilities":["store","cache"],"projects":true,"server":{"command":["/bin/true"]},
			"cache":{"command":["/bin/true"],"version":"tool 1"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	svc := services.New(&cfg, gatewaytest.State(t, dir), nil)

	names := slices.Sorted(maps.Keys(svc.Factories()))
	if strings.Join(names, " ") != "cache records relay shared store units workspace" {
		t.Errorf("factories = %v", names)
	}
	if svc.Samples.MaxFile != 100 || svc.Samples.Quota != 1000 {
		t.Errorf("sample limits = %d, %d", svc.Samples.MaxFile, svc.Samples.Quota)
	}
	if _, _, err := svc.Samples.Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	if e, err := svc.Cache.Entry(gateway.Project{Name: "app", Kind: "re"}, "fw.bin"); err != nil || e.Sample != "fw.bin" {
		t.Errorf("the cache does not see the sample store's sample: %+v, %v", e, err)
	}
}
