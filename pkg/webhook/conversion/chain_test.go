package conversion

import (
	"slices"
	"sync"
	"testing"

	. "github.com/onsi/gomega"
)

func TestFindConversionChainConcurrent(t *testing.T) {
	const crdName = "widgets.example.com"
	storage := NewChainStorage()
	chain := storage.Get(crdName)
	want := []Rule{
		{FromVersion: "v1", ToVersion: "v2"},
		{FromVersion: "v2", ToVersion: "v3"},
		{FromVersion: "v3", ToVersion: "v4"},
	}
	for _, rule := range want {
		chain.Put(rule)
	}

	// Start lookups together before the multi-step path is cached.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			got := storage.FindConversionChain(crdName, Rule{FromVersion: "v1", ToVersion: "v4"})
			if !slices.Equal(got, want) {
				t.Errorf("got conversion path %v, want %v", got, want)
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestFindConversionChainIndependentPaths(t *testing.T) {
	g := NewWithT(t)
	const crdName = "widgets.example.com"
	storage := NewChainStorage()
	chain := storage.Get(crdName)
	for _, rule := range []Rule{
		{FromVersion: "v1", ToVersion: "v2"},
		{FromVersion: "v2", ToVersion: "v3"},
		{FromVersion: "v3", ToVersion: "v4"},
		{FromVersion: "v4", ToVersion: "v5"},
		{FromVersion: "v4", ToVersion: "v6"},
	} {
		chain.Put(rule)
	}

	// Both branches extend the same three-step prefix during the first lookup.
	for _, target := range []string{"v5", "v6"} {
		rule := Rule{FromVersion: "v1", ToVersion: target}
		path := storage.FindConversionChain(crdName, rule)
		g.Expect(path).To(HaveLen(4))
		g.Expect(path[3]).To(Equal(Rule{FromVersion: "v4", ToVersion: target}))

		// Changing a returned path must not affect subsequent lookups.
		path[0] = Rule{}
		g.Expect(chain.SearchPathForRule(rule)[0]).To(Equal(Rule{FromVersion: "v1", ToVersion: "v2"}))
	}
}

func Test_VersionsMatched(t *testing.T) {
	g := NewWithT(t)
	var v0 string
	var v1 string
	var res bool

	v0 = "v1beta1"
	v1 = "v1beta1"
	res = VersionsMatched(v0, v1)
	g.Expect(res).Should(BeTrue(), "Expect that '%s' is matching '%s'.")

	v0 = "a/v1beta1"
	v1 = "v1beta1"
	res = VersionsMatched(v0, v1)
	g.Expect(res).Should(BeTrue(), "Expect that '%s' is matching '%s'.")

	v0 = "a/v1beta1"
	v1 = "a/v1beta1"
	res = VersionsMatched(v0, v1)
	g.Expect(res).Should(BeTrue(), "Expect that '%s' is matching '%s'.")

	v0 = "v1beta1"
	v1 = "a/v1beta1"
	res = VersionsMatched(v0, v1)
	g.Expect(res).Should(BeTrue(), "Expect that '%s' is matching '%s'.")

	// Negative
	v0 = "b/v1beta1"
	v1 = "a/v1beta1"
	res = VersionsMatched(v0, v1)
	g.Expect(res).Should(BeFalse(), "Expect that '%s' is not matching '%s'.")
}
