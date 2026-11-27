package keys

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Both Google providers authenticate with Application Default Credentials, so Workload Identity
// works on GKE.

const (
	gcpKMSPrefix = "gcpkms:"
	gcpSMPrefix  = "gcpsm:"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func crc(b []byte) *wrapperspb.Int64Value {
	return wrapperspb.Int64(int64(crc32.Checksum(b, castagnoli)))
}

// gcpKMS is a key service: Cloud KMS holds the master key and wraps/unwraps data keys; stewrd
// never sees the master key. Needs roles/cloudkms.cryptoKeyEncrypterDecrypter on the key.
type gcpKMS struct {
	keyName string // projects/P/locations/L/keyRings/R/cryptoKeys/K
	client  *kms.KeyManagementClient
}

func openGCPKMS(ctx context.Context, keyName string) (Provider, error) {
	if !strings.HasPrefix(keyName, "projects/") || !strings.Contains(keyName, "/cryptoKeys/") {
		return nil, fmt.Errorf("Cloud KMS key must look like projects/P/locations/L/keyRings/R/cryptoKeys/K, got %q", keyName)
	}
	c, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating Cloud KMS client: %w", err)
	}
	return &gcpKMS{keyName: keyName, client: c}, nil
}

// ID names the key, not a key version: Cloud KMS records the version inside each ciphertext, so
// rotating the key in KMS keeps old wrapped keys readable.
func (g *gcpKMS) ID() string { return gcpKMSPrefix + g.keyName }

func (g *gcpKMS) Wrap(ctx context.Context, dek, aad []byte) ([]byte, error) {
	resp, err := g.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name:                              g.keyName,
		Plaintext:                         dek,
		AdditionalAuthenticatedData:       aad,
		PlaintextCrc32C:                   crc(dek),
		AdditionalAuthenticatedDataCrc32C: crc(aad),
	})
	if err != nil {
		return nil, err
	}
	if !resp.VerifiedPlaintextCrc32C || !resp.VerifiedAdditionalAuthenticatedDataCrc32C ||
		resp.CiphertextCrc32C.GetValue() != crc(resp.Ciphertext).GetValue() {
		return nil, errors.New("Cloud KMS encrypt: integrity check failed")
	}
	return resp.Ciphertext, nil
}

func (g *gcpKMS) Unwrap(ctx context.Context, wrapped, aad []byte) ([]byte, error) {
	resp, err := g.client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name:                              g.keyName,
		Ciphertext:                        wrapped,
		AdditionalAuthenticatedData:       aad,
		CiphertextCrc32C:                  crc(wrapped),
		AdditionalAuthenticatedDataCrc32C: crc(aad),
	})
	if err != nil {
		return nil, err
	}
	if resp.PlaintextCrc32C.GetValue() != crc(resp.Plaintext).GetValue() {
		return nil, errors.New("Cloud KMS decrypt: integrity check failed")
	}
	return resp.Plaintext, nil
}

// openGCPSecretManager reads the master key from a Secret Manager secret version (32 raw bytes,
// or base64 of them) once at startup. Cheaper than KMS, but the master key is then held in
// stewrd's memory. Needs roles/secretmanager.secretAccessor on the secret.
func openGCPSecretManager(ctx context.Context, name string) (Provider, error) {
	if !strings.HasPrefix(name, "projects/") || !strings.Contains(name, "/secrets/") {
		return nil, fmt.Errorf("secret must look like projects/P/secrets/S[/versions/V], got %q", name)
	}
	if !strings.Contains(name, "/versions/") {
		name += "/versions/latest"
	}
	c, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating Secret Manager client: %w", err)
	}
	defer c.Close()
	resp, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
	if err != nil {
		return nil, fmt.Errorf("reading master key from Secret Manager: %w", err)
	}
	data := resp.GetPayload().GetData()
	if want := resp.GetPayload().GetDataCrc32C(); want != 0 && int64(crc32.Checksum(data, castagnoli)) != want {
		return nil, errors.New("Secret Manager: master key failed its integrity check")
	}
	key := data
	if len(key) != 32 {
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(dec) != 32 {
			return nil, errors.New("the secret must hold a 32-byte master key (raw, or base64-encoded)")
		}
		key = dec
	}
	// The ID is derived from the key itself, so moving the same key to a new secret version
	// doesn't orphan existing wrapped keys.
	return newMasterKeyProvider(gcpSMPrefix, key)
}

// Open returns the key provider named by spec:
//
//	local                                                  master key file (or STEWRD_MASTER_KEY)
//	gcpkms://projects/P/locations/L/keyRings/R/cryptoKeys/K  Google Cloud KMS
//	gcpsm://projects/P/secrets/S[/versions/V]               Google Secret Manager
func Open(ctx context.Context, spec, envKey, dataDir string) (Provider, error) {
	switch {
	case spec == "" || spec == "local":
		return LoadLocal(envKey, dataDir)
	case strings.HasPrefix(spec, "gcpkms://"):
		return openGCPKMS(ctx, strings.TrimPrefix(spec, "gcpkms://"))
	case strings.HasPrefix(spec, "gcpsm://"):
		return openGCPSecretManager(ctx, strings.TrimPrefix(spec, "gcpsm://"))
	default:
		return nil, fmt.Errorf("unknown key provider %q (want local, gcpkms://… or gcpsm://…)", spec)
	}
}
