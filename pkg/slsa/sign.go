package slsa

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	intoto "github.com/in-toto/in-toto-golang/in_toto"
	slsav1 "github.com/in-toto/in-toto-golang/in_toto/slsa_provenance/v1"
	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	cosignremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"google.golang.org/protobuf/encoding/protojson"
)

type Signer = dsse.Signer

const (
	DssePayloadType   = "application/vnd.dsse.envelope.v1+json"
	IntotoPayloadType = "application/vnd.in-toto+json"
)

func (*Attester) Sign(ctx context.Context, stmt intoto.Statement, signers ...Signer) ([]byte, error) {
	payload, err := json.Marshal(stmt)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal statement: %v", err)
	}
	pae := dsse.PAE(IntotoPayloadType, payload)

	sigs := make([]dsse.Signature, len(signers))
	for i, signer := range signers {
		keyId, err := signer.KeyID()
		if err != nil {
			return nil, fmt.Errorf("failed to retreive keyid: %v", err)
		}

		sig, err := signer.Sign(ctx, pae)
		if err != nil {
			return nil, fmt.Errorf("failed to sign payload using '%v': %v", keyId, err)
		}

		sigs[i] = dsse.Signature{
			KeyID: keyId,
			Sig:   base64.StdEncoding.EncodeToString(sig),
		}
	}

	envelope := dsse.Envelope{
		PayloadType: IntotoPayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  sigs,
	}

	b, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal envelope: %v", err)
	}

	return b, nil
}

func (*Attester) Write(ctx context.Context, digestStr string, payload []byte, keychain authn.Keychain) (ggcrv1.Image, string, error) {
	bundleMediaType, err := sgbundle.MediaTypeString("0.3")
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate bundle media type string: %w", err)
	}

	bundleBytes, err := dsseEnvelopeToBundle(bundleMediaType, payload)
	if err != nil {
		return nil, "", fmt.Errorf("failed to construct sigstore bundle: %w", err)
	}

	ref, err := name.ParseReference(digestStr)
	if err != nil {
		return nil, "", fmt.Errorf("failed to parse reference: %w", err)
	}

	digest, ok := ref.(name.Digest)
	if !ok {
		return nil, "", fmt.Errorf("reference must be a digest: %s", digestStr)
	}

	remoteOpts := []remote.Option{
		remote.WithContext(ctx),
	}
	if keychain != nil {
		remoteOpts = append(remoteOpts, remote.WithAuthFromKeychain(keychain))
	}
	ociremoteOpts := []cosignremote.Option{
		cosignremote.WithRemoteOptions(remoteOpts...),
	}

	if err := cosignremote.WriteAttestationNewBundleFormat(digest, bundleBytes, slsav1.PredicateSLSAProvenance, ociremoteOpts...); err != nil {
		return nil, "", fmt.Errorf("failed to write attestation bundle: %w", err)
	}

	referrers, err := cosignremote.Referrers(digest, bundleMediaType, ociremoteOpts...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch attestation referrers: %w", err)
	}
	if referrers == nil || len(referrers.Manifests) == 0 {
		return nil, "", fmt.Errorf("no attestation bundle referrers found for %s", digest)
	}

	latest := referrers.Manifests[len(referrers.Manifests)-1]
	referrerRef := digest.Context().Digest(latest.Digest.String())
	img, err := remote.Image(referrerRef, remoteOpts...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch attestation image: %w", err)
	}

	return img, referrerRef.String(), nil
}

func dsseEnvelopeToBundle(bundleMediaType string, envelopeJSON []byte) ([]byte, error) {
	var env dsse.Envelope
	if err := json.Unmarshal(envelopeJSON, &env); err != nil {
		return nil, fmt.Errorf("unmarshaling dsse envelope: %w", err)
	}

	decodedPayload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return nil, fmt.Errorf("decoding dsse payload: %w", err)
	}

	protoSigs := make([]*protodsse.Signature, len(env.Signatures))
	for i, s := range env.Signatures {
		sigBytes, err := base64.StdEncoding.DecodeString(s.Sig)
		if err != nil {
			return nil, fmt.Errorf("decoding signature %d: %w", i, err)
		}
		protoSigs[i] = &protodsse.Signature{
			Sig:   sigBytes,
			Keyid: s.KeyID,
		}
	}

	verificationMaterial := &protobundle.VerificationMaterial{}
	if len(env.Signatures) > 0 {
		verificationMaterial.Content = &protobundle.VerificationMaterial_PublicKey{
			PublicKey: &protocommon.PublicKeyIdentifier{
				Hint: env.Signatures[0].KeyID,
			},
		}
	}

	pbBundle := &protobundle.Bundle{
		MediaType:            bundleMediaType,
		VerificationMaterial: verificationMaterial,
		Content: &protobundle.Bundle_DsseEnvelope{
			DsseEnvelope: &protodsse.Envelope{
				PayloadType: env.PayloadType,
				Payload:     decodedPayload,
				Signatures:  protoSigs,
			},
		},
	}

	return protojson.Marshal(pbBundle)
}
