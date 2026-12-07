package media

import (
	"bytes"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// The declared MIME type is untrusted input. It is checked against an allow-list when the upload is
// created, the first bytes are checked against the container signatures when it finishes, and the
// probe (P1-05) decides what the file really is.
var allowedByRole = map[string]map[string]bool{
	"master": {
		"audio/mpeg": true, "audio/mp3": true, "audio/mp4": true, "audio/x-m4a": true, "audio/aac": true,
		"audio/wav": true, "audio/x-wav": true, "audio/wave": true, "audio/flac": true, "audio/x-flac": true,
		"audio/ogg": true, "audio/opus": true, "video/mp4": true, "video/quicktime": true, "video/webm": true,
		"audio/webm": true, "video/x-matroska": true,
	},
	"artwork": {"image/jpeg": true, "image/png": true, "image/webp": true},
}

// allowedMIME returns the normalized (lower case, parameters stripped) type and whether the role accepts it.
func allowedMIME(role, declared string) (string, bool) {
	t, _, err := mime.ParseMediaType(declared)
	if err != nil {
		return "", false
	}
	t = strings.ToLower(t)
	return t, allowedByRole[role][t]
}

// sniffOK reports whether the first bytes of an upload look like a container the role accepts. It rejects
// the obvious mismatches (an executable or an HTML page renamed to .mp3) cheaply; it does not validate.
func sniffOK(role string, head []byte) bool {
	if role == "artwork" {
		switch http.DetectContentType(head) {
		case "image/jpeg", "image/png", "image/webp":
			return true
		}
		return false
	}
	switch {
	case len(head) >= 3 && bytes.Equal(head[:3], []byte("ID3")): // MP3 with an ID3v2 tag
		return true
	case len(head) >= 2 && head[0] == 0xFF && head[1]&0xE0 == 0xE0: // MPEG audio frame sync, ADTS
		return true
	case len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WAVE")):
		return true
	case len(head) >= 4 && bytes.Equal(head[:4], []byte("fLaC")):
		return true
	case len(head) >= 4 && bytes.Equal(head[:4], []byte("OggS")):
		return true
	case len(head) >= 12 && bytes.Equal(head[4:8], []byte("ftyp")): // MP4, M4A, MOV
		return true
	case len(head) >= 4 && bytes.Equal(head[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}): // Matroska, WebM
		return true
	}
	return false
}

var extRE = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// extension returns the lower-case extension of name without the dot, or "bin".
func extension(name string) string {
	e := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	if extRE.MatchString(e) {
		return e
	}
	return "bin"
}

// masterKey is the immutable object key of one asset version (conventions rule 5): the asset ID and the
// version make it unique, and the checksum in the name means a different content can never share it.
func masterKey(role string, show, episode, asset string, version int, sha256, fileName string) string {
	dir := "masters"
	if role == "artwork" {
		dir = "artwork"
	}
	return dir + "/" + show + "/" + episode + "/" + asset + "/v" + strconv.Itoa(version) + "/" + sha256 + "." + extension(fileName)
}
