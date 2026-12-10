package nodecmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Zenoglyphs-VM/zvm-core/release"
	"github.com/Zenoglyphs-VM/zvm-core/store"
	"github.com/Zenoglyphs-VM/zvm-node/api"
	"github.com/Zenoglyphs-VM/zvm-node/internal/testfixture"
	"github.com/Zenoglyphs-VM/zvm-node/node"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestReleaseInputsAreAllOrNoneBeforeReadingConfiguration(t *testing.T) {
	for mask := 1; mask < 15; mask++ {
		var paths [4]string
		for i := range paths {
			if mask&(1<<i) != 0 {
				paths[i] = "missing-fixture"
			}
		}
		if _, _, err := loadReleaseConfiguration("missing-config", paths); err == nil || err.Error() != "release manifest, policy, signatures and trusted keys must be configured together" {
			t.Fatal("partial release inputs did not fail before filesystem access")
		}
	}
}

func TestReleaseConfigurationUsesTheExactVerifiedStartupBytes(t *testing.T) {
	raw, err := os.ReadFile("../zvm-core/web/test/fixtures/release-assertion.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Assertion   release.Assertion
		TrustedKeys release.TrustedKeys
	}
	if json.Unmarshal(raw, &v) != nil {
		t.Fatal("bad public fixture")
	}
	message, err := base64.StdEncoding.DecodeString(v.Assertion.SigningMessage)
	if err != nil {
		t.Fatal(err)
	}
	manifest := bytes.TrimPrefix(message, []byte("ZVM release manifest v1\n"))
	m, err := release.DecodeManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// Reconstruct the independently selected synthetic fixture policy. A real
	// deployment obtains this from review, never from a queried node/manifest.
	p := release.Policy{Schema: 1, MinSignatures: 2}
	for _, r := range m.Repositories {
		p.Repositories = append(p.Repositories, r.Name)
	}
	for _, a := range m.Toolchains {
		p.Toolchains = append(p.Toolchains, a.ID)
	}
	for _, a := range m.Images {
		p.Images = append(p.Images, a.ID)
	}
	for _, a := range m.Compilers {
		p.Compilers = append(p.Compilers, a.ID)
	}
	for _, c := range m.Contracts {
		p.Contracts = append(p.Contracts, c.ID)
	}
	for _, f := range m.Files {
		p.Files = append(p.Files, release.FileRequirement{ID: f.ID, Kind: f.Kind, Repository: f.Repository, Path: f.Path})
	}
	if fingerprint, err := p.Fingerprint(); err != nil || fingerprint != m.PolicySHA256 {
		t.Fatal("independent fixture policy differs from its signed pin")
	}
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		name = filepath.Join(dir, name)
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	if os.WriteFile(manifestPath, manifest, 0600) != nil {
		t.Fatal("write manifest")
	}
	paths := [4]string{manifestPath, write("policy.json", p), write("signatures.json", v.Assertion.Signatures), write("keys.json", v.TrustedKeys)}
	config, err := os.ReadFile("../zvm-core/chains/l2/rollup.json")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "rollup.json")
	if os.WriteFile(configPath, config, 0600) != nil {
		t.Fatal("write config")
	}
	cfg, a, err := loadReleaseConfiguration(configPath, paths)
	if err != nil || a == nil || cfg == nil || a.EpochSHA256 != v.Assertion.EpochSHA256 || a.RuntimeObserved {
		t.Fatalf("verified configuration did not bind: %v", err)
	}
	if os.WriteFile(configPath, append(config, '\n'), 0600) != nil {
		t.Fatal("change config")
	}
	t.Run("public observations retain their startup bindings", func(t *testing.T) {
		db, err := store.Open(filepath.Join(dir, "node.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		apiConfig := api.Config{
			Rollup: cfg, Release: a, DB: db, Deriver: &node.Deriver{Cfg: cfg},
		}
		wirePath := os.Getenv("ZVM_TEST_STATUS_AGREEMENT_EXPORT")
		replies := make(map[string][]byte)
		if wirePath != "" {
			// The info handler also looks up an optional live header. This
			// in-process RPC server leaves that lookup unavailable.
			rpcServer := rpc.NewServer()
			t.Cleanup(rpcServer.Stop)
			apiConfig.Eth = ethclient.NewClient(rpc.DialInProc(rpcServer))
			t.Cleanup(apiConfig.Eth.Close)
		}
		handler := api.New(apiConfig).Handler()
		request := func(path string, dst any) {
			t.Helper()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK || (path != "/api/info" && w.Header().Get("Cache-Control") != "no-store") ||
				json.Unmarshal(w.Body.Bytes(), dst) != nil {
				t.Fatalf("invalid startup observation at %s", path)
			}
			if wirePath != "" {
				replies[path] = bytes.Clone(w.Body.Bytes())
			}
		}
		var assertion release.Assertion
		request("/api/release", &assertion)
		if assertion.ManifestSHA256 != a.ManifestSHA256 || assertion.EpochSHA256 != a.EpochSHA256 ||
			assertion.SigningMessage != a.SigningMessage || assertion.RuntimeObserved {
			t.Fatal("release endpoint did not preserve the verified declaration")
		}
		var epoch struct {
			Schema             int    `json:"schema"`
			L1ChainID          string `json:"l1ChainId"`
			L2ChainID          string `json:"l2ChainId"`
			L2GenesisHash      string `json:"l2GenesisHash"`
			LoadedRollupSHA256 string `json:"loadedRollupSha256"`
		}
		request("/api/epoch", &epoch)
		loaded, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		loadedDigest := fmt.Sprintf("%x", sha256.Sum256(loaded))
		if epoch.Schema != 1 || epoch.L1ChainID != m.Epoch.L1ChainID ||
			epoch.L2ChainID != m.Epoch.L2ChainID || epoch.L2GenesisHash != m.Epoch.L2GenesisHash ||
			epoch.LoadedRollupSHA256 != loadedDigest ||
			epoch.LoadedRollupSHA256 == m.Epoch.RollupSHA256 {
			t.Fatal("epoch endpoint did not preserve the loaded configuration fingerprint")
		}
		if wirePath != "" {
			var info json.RawMessage
			request("/api/info", &info)
			writeStatusAgreementFixture(t, wirePath, loadedDigest, replies)
		}
	})
	if _, _, err := loadReleaseConfiguration(configPath, paths); err == nil {
		t.Fatal("a different but parse-equivalent configuration was accepted")
	}
	if _, a, err := loadReleaseConfiguration(configPath, [4]string{}); err != nil || a != nil {
		t.Fatal("unconfigured release mode fabricated an identity")
	}
}

func TestStatusAgreementExportsEnforcedProtocolPolicy(t *testing.T) {
	fixture := testfixture.NewProtocol(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "protocol-status.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	client := ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(client.Close)
	handler := api.New(api.Config{
		Rollup: fixture.Config, Release: fixture.Assertion, DB: db, Eth: client,
		Deriver: &node.Deriver{Cfg: fixture.Config, Protocol: fixture.Guard},
	}).Handler()

	replies := make(map[string][]byte, 3)
	for _, path := range []string{"/api/info", "/api/release", "/api/epoch"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("invalid status observation at %s", path)
		}
		replies[path] = bytes.Clone(w.Body.Bytes())
	}
	var observation struct {
		Protocol node.ProtocolStatus `json:"protocol"`
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(fixture.Policy))
	if json.Unmarshal(replies["/api/info"], &observation) != nil || !observation.Protocol.Enforced ||
		observation.Protocol.Blocked || observation.Protocol.PolicySHA256 != digest {
		t.Fatal("the Node response did not identify the enforced, release-pinned protocol policy")
	}
	loaded, err := json.Marshal(fixture.Config)
	if err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("ZVM_TEST_STATUS_PROTOCOL_EXPORT"); path != "" {
		writeStatusAgreementFixture(t, path, fmt.Sprintf("%x", sha256.Sum256(loaded)), replies)
	}
}

func writeStatusAgreementFixture(t *testing.T, path, loadedDigest string, replies map[string][]byte) {
	t.Helper()
	data, err := json.Marshal(struct {
		Schema                   int               `json:"schema"`
		ExpectedLoadedRollupHash string            `json:"expectedLoadedRollupSha256"`
		Responses                map[string][]byte `json:"responses"`
	}{1, loadedDigest, replies})
	if err != nil || len(data) > 64<<10 {
		t.Fatalf("invalid Status agreement fixture: %v", err)
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal("could not exclusively create the Status agreement fixture")
	}
	_, writeErr := out.Write(data)
	if closeErr := out.Close(); writeErr != nil || closeErr != nil {
		t.Fatal("could not write the complete Status agreement fixture")
	}
}
