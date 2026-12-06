package agenteval

import "testing"

func TestFrozenOfficialModelPriceCatalogResolvesBothFamiliesUnderOneDigest(t *testing.T) {
	catalog := FrozenOfficialModelPriceCatalog()
	digest, err := catalog.SHA256()
	if err != nil || !validSHA256(digest) {
		t.Fatalf("catalog digest=%q err=%v", digest, err)
	}
	glm, found, err := catalog.Resolve("glm-5.3", "")
	if err != nil || !found || glm.InputMicrosPerMillion != 1_400_000 || glm.CacheReadMicrosPerMillion != 260_000 || glm.OutputMicrosPerMillion != 4_400_000 {
		t.Fatalf("GLM rate=%+v found=%v err=%v", glm, found, err)
	}
	deepseek, found, err := catalog.Resolve("deepseek-v4-pro", "off_peak")
	if err != nil || !found || deepseek.InputMicrosPerMillion != 660_000 || deepseek.CacheReadMicrosPerMillion != 22_000 || deepseek.OutputMicrosPerMillion != 1_980_000 {
		t.Fatalf("DeepSeek rate=%+v found=%v err=%v", deepseek, found, err)
	}
	if _, _, err = catalog.Resolve("deepseek-v4-pro", ""); err == nil {
		t.Fatal("time-dependent DeepSeek pricing accepted an implicit tier")
	}
	flash, found, err := catalog.Resolve("deepseek-v4-flash", "off_peak")
	if err != nil || !found || flash.InputMicrosPerMillion != 150_000 || flash.CacheReadMicrosPerMillion != 3_000 || flash.OutputMicrosPerMillion != 600_000 {
		t.Fatalf("DeepSeek Flash rate=%+v found=%v err=%v", flash, found, err)
	}
	if _, _, err = catalog.Resolve("deepseek-v4-flash", ""); err == nil {
		t.Fatal("time-dependent DeepSeek Flash pricing accepted an implicit tier")
	}
}
