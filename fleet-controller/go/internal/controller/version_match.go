package controller

import "strings"

// reportedVersionMatchesTag returns true when a gateway's reported
// GATEWAY_IMAGE_TAG matches the expected image tag, including when VM bundle
// pinning preserved a prior tag alias carrying the exact same immutable digest.
func reportedVersionMatchesTag(reported, expected string) bool {
	if reported == "" || expected == "" {
		return false
	}
	wantTag, wantDigest, wantHasDigest := strings.Cut(expected, "@")
	if wantTag == "" {
		return false
	}
	if reported == expected || reported == wantTag {
		return true
	}
	if !wantHasDigest || !digestPattern.MatchString(wantDigest) {
		return false
	}
	gotTag, gotDigest, gotHasDigest := strings.Cut(reported, "@")
	return gotHasDigest && gotTag != "" && !strings.ContainsAny(gotTag, "/:@ \t\r\n") && gotDigest == wantDigest
}

func reportedVersionMatchesImage(reported, image string) bool {
	ref, digest, hasDigest := strings.Cut(image, "@")
	i := strings.LastIndex(ref, ":")
	if i <= strings.LastIndex(ref, "/") || i < 0 {
		return false
	}
	expected := ref[i+1:]
	if hasDigest {
		expected += "@" + digest
	}
	return reportedVersionMatchesTag(reported, expected)
}
