package hobbyrecovery

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStreamGCMMatchesStdlibCipherGCM(t *testing.T) {
	key := make([]byte, 32)
	nonce := make([]byte, 12)
	for i := range key {
		key[i] = byte(i + 1)
	}
	for i := range nonce {
		nonce[i] = byte(i + 10)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}

	for _, aadLen := range []int{0, 1, 15, 16, 17, 137} {
		for _, ptLen := range []int{0, 1, 7, 15, 16, 17, 31, 32, 33, 4097, 65537} {
			aad := make([]byte, aadLen)
			pt := make([]byte, ptLen)
			for i := range aad {
				aad[i] = byte(i*3 + 5)
			}
			for i := range pt {
				pt[i] = byte(i*7 + 11)
			}

			expectedFull := aead.Seal(nil, nonce, pt, aad)
			expectedCT := expectedFull[:len(pt)]
			expectedTag := expectedFull[len(pt):]

			enc, err := newStreamGCM(key, nonce, aad, true)
			if err != nil {
				t.Fatal(err)
			}
			gotCT := make([]byte, len(pt))
			for off := 0; off < len(pt); off += 13 {
				end := off + 13
				if end > len(pt) {
					end = len(pt)
				}
				enc.Process(gotCT[off:end], pt[off:end])
			}
			gotTag := enc.Tag()
			if !bytes.Equal(gotCT, expectedCT) {
				t.Fatalf("aad=%d pt=%d ciphertext mismatch", aadLen, ptLen)
			}
			if !bytes.Equal(gotTag[:], expectedTag) {
				t.Fatalf("aad=%d pt=%d tag mismatch: got %x want %x", aadLen, ptLen, gotTag, expectedTag)
			}

			dec, err := newStreamGCM(key, nonce, aad, false)
			if err != nil {
				t.Fatal(err)
			}
			gotPT := make([]byte, len(pt))
			for off := 0; off < len(gotCT); off += 19 {
				end := off + 19
				if end > len(gotCT) {
					end = len(gotCT)
				}
				dec.Process(gotPT[off:end], gotCT[off:end])
			}
			if err := dec.VerifyTag(gotTag[:]); err != nil {
				t.Fatalf("aad=%d pt=%d verify failed: %v", aadLen, ptLen, err)
			}
			if !bytes.Equal(gotPT, pt) {
				t.Fatalf("aad=%d pt=%d plaintext mismatch", aadLen, ptLen)
			}

			badTag := gotTag
			badTag[0] ^= 1
			if err := dec.VerifyTag(badTag[:]); err == nil {
				t.Fatalf("expected bad tag rejection")
			}
		}
	}
}

func TestSealAndVerifyHobbyHomeEnvelope(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPem := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))

	in := EnvelopeInput{
		AttemptID:  strings.Repeat("c", 64),
		PodUID:     "040cb6a0-870b-4b97-85f2-f54cebcf6e27",
		KeyVersion: "projects/fixture/locations/us-central1/keyRings/private/cryptoKeys/recovery/cryptoKeyVersions/1",
		KeyPem:     keyPem,
	}
	plaintext := []byte("real synthetic data from the retained home\n")
	var sealed bytes.Buffer
	sealCalls := 0
	proof, err := SealHobbyHome(context.Background(), in, bytes.NewReader(plaintext), &sealed, func() error {
		sealCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("SealHobbyHome failed: %v", err)
	}
	if sealCalls != 2 {
		t.Fatalf("sealCalls=%d", sealCalls)
	}
	if bytes.Contains(sealed.Bytes(), plaintext) {
		t.Fatal("plaintext leaked into sealed bytes")
	}
	ptSum := sha256.Sum256(plaintext)
	ctSum := sha256.Sum256(sealed.Bytes())
	if proof.OwnerManifestSha256 != hex.EncodeToString(ptSum[:]) || proof.CipherSha256 != hex.EncodeToString(ctSum[:]) {
		t.Fatalf("unexpected proof: %+v", proof)
	}

	raw := sealed.Bytes()
	headerLen := int(binary.BigEndian.Uint32(raw[:4]))
	var hdr EnvelopeHeader
	if err := json.Unmarshal(raw[4:4+headerLen], &hdr); err != nil {
		t.Fatal(err)
	}
	wrapped, _ := base64.StdEncoding.DecodeString(hdr.WrappedDataKey)
	dataKey, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, priv, wrapped, nil)
	if err != nil {
		t.Fatal(err)
	}

	var decrypted bytes.Buffer
	gotProof, err := VerifyHobbyHomeEnvelope(context.Background(), bytes.NewReader(raw), ExpectedOperation{
		AttemptID:  in.AttemptID,
		PodUID:     in.PodUID,
		KeyVersion: in.KeyVersion,
	}, dataKey, func() error { return nil }, func(b []byte) error {
		decrypted.Write(b)
		return nil
	})
	if err != nil || gotProof != proof || !bytes.Equal(decrypted.Bytes(), plaintext) {
		t.Fatalf("verify failed: proof=%+v err=%v pt=%q", gotProof, err, decrypted.String())
	}

	if _, err := VerifyHobbyHomeEnvelope(context.Background(), bytes.NewReader(raw), ExpectedOperation{
		AttemptID:  strings.Repeat("a", 64),
		PodUID:     in.PodUID,
		KeyVersion: in.KeyVersion,
	}, dataKey, func() error { return nil }, nil); err == nil || !strings.Contains(err.Error(), "exact operation") {
		t.Fatalf("expected operation mismatch error, got %v", err)
	}

	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-1] ^= 1
	if _, err := VerifyHobbyHomeEnvelope(context.Background(), bytes.NewReader(corrupt), ExpectedOperation{
		AttemptID:  in.AttemptID,
		PodUID:     in.PodUID,
		KeyVersion: in.KeyVersion,
	}, dataKey, func() error { return nil }, nil); err == nil {
		t.Fatal("expected corrupt tag rejection")
	}

	var aborted bytes.Buffer
	lateCalls := 0
	if _, err := SealHobbyHome(context.Background(), in, bytes.NewReader(plaintext), &aborted, func() error {
		lateCalls++
		if lateCalls == 2 {
			return errors.New("lost seal during transfer")
		}
		return nil
	}); err == nil {
		t.Fatal("expected late seal failure")
	}
	if _, err := VerifyHobbyHomeEnvelope(context.Background(), bytes.NewReader(aborted.Bytes()), ExpectedOperation{
		AttemptID:  in.AttemptID,
		PodUID:     in.PodUID,
		KeyVersion: in.KeyVersion,
	}, dataKey, func() error { return nil }, nil); err == nil {
		t.Fatal("aborted stream must not verify")
	}
}

func TestAssertRetainedHobbySealAndRunVerifyValidation(t *testing.T) {
	dir := t.TempDir()
	claimFile := filepath.Join(dir, "claim.json")
	ownerFile := filepath.Join(dir, "owner.json")
	recFile := filepath.Join(dir, "recovery.json")
	prefix := filepath.Join(dir, "marker")

	attemptID := strings.Repeat("d", 64)
	podUID := "8afff836-dc31-49c0-afd4-78c18ddbdba7"
	tag := "gateway@sha256:" + strings.Repeat("e", 64)

	env := map[string]string{
		"K8S_NAMESPACE":              "octogee",
		"POD_UID":                    podUID,
		"GATEWAY_ID":                 "gw-alice",
		"OCTOGEE_CHECKPOINT_SLOT_ID": "gw-alice",
	}
	paths := SealPaths{
		ClaimPath:     claimFile,
		LiveOwnerPath: ownerFile,
		RecoveryPath:  recFile,
		MarkerPrefix:  prefix,
	}

	if err := os.WriteFile(claimFile, []byte(`{"version":2,"mode":"live","namespace":"octogee","slotId":"gw-alice","gatewayId":"gw-alice","podUid":"`+podUID+`","uid":"uid-1","slug":"alice","assignmentEpoch":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recFile, []byte(`{"attemptId":"`+attemptID+`","phase":"seal","gatewayImageTag":"`+tag+`","namespace":"octogee","slotId":"gw-alice","gatewayId":"gw-alice","podUid":"`+podUID+`","uid":"uid-1","slug":"alice","assignmentEpoch":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownerFile, []byte(`["uid-1","alice",0,"gw-alice","`+podUID+`","octogee"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefix+"-recovery-sealed", []byte(`["`+attemptID+`","`+podUID+`","`+tag+`"]`), 0o600); err != nil {
		t.Fatal(err)
	}

	rec, err := AssertRetainedHobbySeal(attemptID, "gateway", func(k string) string { return env[k] }, paths)
	if err != nil || rec.AttemptID != attemptID {
		t.Fatalf("AssertRetainedHobbySeal failed: rec=%+v err=%v", rec, err)
	}

	var out bytes.Buffer
	err = RunVerifyWithIO(context.Background(), strings.NewReader("{\"podUid\":\"wrong\"}\n"), &out, VerifyOptions{
		LookupEnv: func(k string) string { return env[k] },
	})
	if err == nil || !strings.Contains(err.Error(), "exact Pod") {
		t.Fatalf("expected Pod mismatch, got %v", err)
	}
}
