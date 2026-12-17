package llm

import (
	"strings"
	"testing"
)

func TestRankEndpoints(t *testing.T) {
	up, down := 100.0, 50.0
	ep := func(tag, in, out, cached string, uptime *float64, tools bool) endpointInfo {
		e := endpointInfo{Tag: tag, Uptime: uptime}
		if q := strings.SplitN(tag, "/", 2); len(q) == 2 {
			e.Quant = q[1]
		}
		e.Pricing.Prompt, e.Pricing.Completion, e.Pricing.CacheRead = in, out, cached
		if tools {
			e.Params = []string{"tools"}
		}
		return e
	}
	eps := []endpointInfo{
		ep("dear/fp8", "0.0000003", "0.0000012", "0.000000006", &up, true),
		ep("cheap/fp8", "0.00000002", "0.0000002", "0.000000001", &up, true),
		ep("cheaper/fp4", "0.00000001", "0.0000001", "0.0000000005", &up, true),  // quantized
		ep("cheaper/int8", "0.00000001", "0.0000001", "0.0000000005", &up, true), // quantized
		ep("nocache", "0.00000004", "0.0000002", "", &up, true),                  // cached tokens at full price: 0.88*0.04 beats only dear
		ep("flaky", "0.00000001", "0.0000001", "0.000000001", &down, true),       // uptime 50%
		ep("spare/spot", "0.00000001", "0.0000001", "0.000000001", &up, true),
		ep("notools", "0.00000001", "0.0000001", "0.000000001", &up, false),
		ep("mid/fp8", "0.00000008", "0.00000033", "0.000000002", nil, true),
	}
	got := orderTags(rankEndpoints(eps, true))
	want := []string{"cheap/fp8", "mid/fp8", "nocache"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if any := rankEndpoints(eps, false); any[0].tag != "notools" {
		t.Fatalf("without tools the tool-less endpoint is eligible: %v", any)
	}
	if !ignoredEndpoint([]string{"Sail Research"}, rankedEndpoint{tag: "sail-research/fp4"}) || ignoredEndpoint([]string{"Relace"}, rankedEndpoint{tag: "sail-research/fp4"}) {
		t.Fatal("ignoredEndpoint maps provider names to tag slugs")
	}
}
