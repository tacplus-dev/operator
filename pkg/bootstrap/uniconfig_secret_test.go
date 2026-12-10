// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The uni-config Secret, when it exists, is the operator's only source; absent,
// config.* is, as before. A pair, an invalid document or a failed GET is
// refused, and no error or log line carries a secret value.
func TestUseUniConfigSecret(t *testing.T) {
	const namespace = "schematic"
	resource := schema.GroupResource{Resource: "secrets"}
	fixture := uniConfigFixture(t)
	want, err := LoadConfig(fixture)
	if err != nil {
		t.Fatal(err)
	}
	uc, err := AssembleUniConfig(fixture)
	if err != nil {
		t.Fatal(err)
	}
	uc.Secrets.OauthAppleSigninKeyP8 = testAppleKey
	uc.SecretVersions["oauth_apple_signin_key_p8"] = testVersion("apple", 1)
	data := mustUniConfigYAML(t, uc)
	digest, err := UniConfigDigest(uc)
	if err != nil {
		t.Fatal(err)
	}

	pki := want.GetPki()
	secretValues := []string{testAppleKey, "glpat-registry", "sk-shared",
		pki.GetRootCa().GetKey().GetBase64(), pki.GetClusterCa().GetKey().GetBase64()}
	for _, chain := range pki.GetNodeTls() {
		secretValues = append(secretValues, chain.GetKey().GetBase64())
	}
	for _, chain := range pki.GetNodeSigningCa() {
		secretValues = append(secretValues, chain.GetKey().GetBase64())
	}
	missingCrypto := proto.CloneOf(uc)
	missingCrypto.Secrets.Crypto = ""
	unpinned := editUniConfig(t, func(d map[string]any) {
		delete(child(d, "operator", "image_digests"), "kernel")
	})
	secret := func(data []byte) *corev1.Secret {
		return &corev1.Secret{Data: map[string][]byte{"uni-config": data}}
	}
	for _, tc := range []struct {
		name      string
		secret    *corev1.Secret
		getErr    error
		legacy    []string
		wantError string
	}{
		{name: "absent", getErr: apierrors.NewNotFound(resource, "uni-config"), legacy: []string{"config.settings"}},
		{name: "present", secret: secret(data)},
		{name: "unknown field", secret: secret(append(bytes.Clone(data), []byte("\nbogus_field: 1\n")...)), wantError: "bogus_field"},
		{name: "missing crypto", secret: secret(mustUniConfigYAML(t, missingCrypto)), wantError: "secrets.crypto"},
		{name: "unpinned kernel", secret: secret(unpinned), wantError: "images must be pinned by digest"},
		{name: "settings conflict", secret: secret(data), legacy: []string{"config.settings"}, wantError: "config.settings"},
		{name: "bundle conflict", secret: secret(data), legacy: []string{"config.bundle"}, wantError: "config.bundle"},
		{name: "credentials-only bundle", secret: secret(data), legacy: []string{"creds/x"}, wantError: "config.bundle"},
		{name: "crypto and images conflict", secret: secret(data), legacy: []string{"config.crypto", "config.images"}, wantError: "config.crypto, config.images"},
		{name: "forbidden", getErr: apierrors.NewForbidden(resource, "uni-config", fmt.Errorf("server detail: %s", testAppleKey)), wantError: "schematic/uni-config"},
		{name: "missing key", secret: &corev1.Secret{Data: map[string][]byte{"other": []byte(testAppleKey)}}, wantError: `Secret schematic/uni-config has no key "uni-config"`},
		{name: "empty key", secret: secret(nil), wantError: `Secret schematic/uni-config has no key "uni-config"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := t.TempDir()
			expand := filepath.Join(t.TempDir(), "uni-config")
			if tc.name != "credentials-only bundle" {
				writeTestFile(t, filepath.Join(legacy, OperatorSettingsFile), "")
				writeTestFile(t, filepath.Join(legacy, OperatorCryptoFile), " \n\t")
			}
			for _, value := range tc.legacy {
				switch value {
				case "config.settings":
					writeTestFile(t, filepath.Join(legacy, OperatorSettingsFile), "fqdn: legacy.example.com")
				case "config.crypto":
					writeTestFile(t, filepath.Join(legacy, OperatorCryptoFile), "pki: {}")
				case "config.images":
					writeTestFile(t, filepath.Join(legacy, OperatorImagesFile), "")
				case "config.bundle":
					if err := os.Mkdir(filepath.Join(legacy, "services"), 0700); err != nil {
						t.Fatal(err)
					}
				case "creds/x":
					writeTestFile(t, filepath.Join(legacy, value), "credential")
				}
			}

			get := func(ctx context.Context, ns, name string) (*corev1.Secret, error) {
				if ns != namespace || name != "uni-config" {
					t.Fatalf("unexpected Secret GET %s/%s", ns, name)
				}
				return tc.secret, tc.getErr
			}
			core, logs := observer.New(zap.DebugLevel)
			dir, loaded, err := useUniConfigSecret(t.Context(), get, namespace, legacy, expand, zap.New(core))
			diagnostics := fmt.Sprint(err)
			for _, entry := range logs.All() {
				diagnostics += entry.Message + fmt.Sprint(entry.ContextMap())
			}
			for _, value := range secretValues {
				if strings.Contains(diagnostics, value) {
					t.Fatal("secret material in the error or log")
				}
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				if len(tc.legacy) > 0 && !strings.Contains(err.Error(), "Secret schematic/uni-config") {
					t.Errorf("conflict omits the Secret: %v", err)
				}
				if tc.getErr != nil && !apierrors.IsForbidden(err) {
					t.Errorf("GET error was not preserved: %v", err)
				}
				if dir != "" || loaded != nil {
					t.Error("failed load returned a config source")
				}
			} else if err != nil {
				t.Fatal(err)
			}

			if tc.wantError != "" || tc.secret == nil {
				if tc.wantError == "" && (dir != legacy || loaded != nil) {
					t.Error("absent Secret did not select the legacy directory")
				}
				if _, err := os.Stat(expand); !os.IsNotExist(err) {
					t.Error("unexpected expansion directory")
				}
				if logs.Len() != 0 {
					t.Error("unexpected log entries")
				}
				return
			}

			if dir != expand || !bytes.Equal(loaded, data) {
				t.Fatal("did not return the expansion and original Secret bytes")
			}
			got, err := LoadConfig(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, want) {
				t.Error("expanded operator config or crypto differs from the Secret")
			}
			for path, mode := range map[string]os.FileMode{dir: 0700, filepath.Join(dir, OperatorCryptoFile): 0600} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Errorf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
				}
			}
			fields := map[string]any{"namespace": namespace, "secret": "uni-config", "digest": digest}
			entries := logs.All()
			if len(entries) != 1 || entries[0].Level != zap.InfoLevel || entries[0].Message != "running from the uni-config Secret" || !reflect.DeepEqual(entries[0].ContextMap(), fields) {
				t.Error("expected a single Info entry naming the Secret, namespace and record digest")
			}
		})
	}
}

func TestRunOperatorRequiresInClusterAPIForUniConfigSecret(t *testing.T) {
	previousLogger := zap.L()
	t.Cleanup(func() { zap.ReplaceGlobals(previousLogger) })
	t.Setenv("POD_NAMESPACE", "schematic")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("SCHEMATIC_OPERATOR_DIR", t.TempDir())
	err := runOperator(rootCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "reading the uni-config Secret needs the in-cluster API:") {
		t.Fatalf("unexpected startup error: %v", err)
	}
}

func TestWatchUniConfigSecretRetriesAStalledGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = time.Second
		calls := 0
		get := func(ctx context.Context, ns, name string) (*corev1.Secret, error) {
			calls++
			if calls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &corev1.Secret{Data: map[string][]byte{name: []byte("new")}}, nil
		}
		changed := watchUniConfigSecret(t.Context(), get, "schematic", []byte("loaded"), interval)
		select {
		case <-changed:
			if calls != 2 {
				t.Fatalf("reported a change after %d GETs, want 2", calls)
			}
		case <-time.After(4 * interval):
			t.Fatal("stalled GET prevented the next poll from reporting a change")
		}
	})
}

// A changed or deleted Secret restarts the operator; a transient error does not.
func TestWatchUniConfigSecret(t *testing.T) {
	resource := schema.GroupResource{Resource: "secrets"}
	for _, tc := range []struct {
		name string
		data []byte
		err  error
	}{
		{name: "changed", data: []byte("new")},
		{name: "key removed"},
		{name: "deleted", err: apierrors.NewNotFound(resource, "uni-config")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				loaded := []byte("loaded")
				calls := 0
				get := func(ctx context.Context, ns, name string) (*corev1.Secret, error) {
					if ns != "schematic" || name != "uni-config" {
						t.Errorf("unexpected Secret GET %s/%s", ns, name)
					}
					calls++
					switch calls {
					case 1:
						return &corev1.Secret{Data: map[string][]byte{name: loaded}}, nil
					case 2:
						return nil, apierrors.NewServiceUnavailable("try again")
					}
					return &corev1.Secret{Data: map[string][]byte{name: tc.data}}, tc.err
				}
				changed := watchUniConfigSecret(t.Context(), get, "schematic", loaded, time.Second)
				synctest.Wait()
				for tick := 1; tick <= 3; tick++ {
					time.Sleep(time.Second)
					synctest.Wait()
					select {
					case <-changed:
						if tick != 3 {
							t.Fatalf("reported a change on GET %d", tick)
						}
					default:
						if tick == 3 {
							t.Fatal("missed the change after retrying")
						}
					}
				}
			})
		})
	}
}
