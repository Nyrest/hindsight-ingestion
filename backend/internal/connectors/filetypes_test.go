package connectors

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestVideoFileGroup(t *testing.T) {
	for _, extension := range []string{"MP4", "mov", "mkv", "avi", "m4v", "mpeg", "mpg"} {
		if got := FileGroup("recording."+extension, "application/octet-stream"); got != GroupVideos {
			t.Errorf("expected a video for %s, got %q", extension, got)
		}
	}
	for _, tc := range []struct{ name, mime, want string }{
		{"clip", "video/mp4", GroupVideos},
		{"clip.WebM", "VIDEO/WEBM; codecs=vp9", GroupVideos},
		{"audio.webm", "audio/webm", GroupAudios},
		{"audio.webm", "", GroupAudios},
		{"audio.webm", "application/octet-stream", GroupAudios},
		{"note.md", "video/mp4", GroupPlainText},
	} {
		if got := FileGroup(tc.name, tc.mime); got != tc.want {
			t.Errorf("FileGroup(%q, %q) = %q, want %q", tc.name, tc.mime, got, tc.want)
		}
	}
}

func TestVideoPolicyIsOptIn(t *testing.T) {
	var legacy FilePolicy
	if err := json.Unmarshal([]byte(`{"plainText":true,"documents":true,"images":true,"audios":true}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if DefaultFilePolicy.Allows(GroupVideos) || legacy.Allows(GroupVideos) || !legacy.Allows(GroupAudios) {
		t.Fatal("the video policy must not change existing defaults")
	}
	var videos FilePolicy
	if err := json.Unmarshal([]byte(`{"videos":true}`), &videos); err != nil {
		t.Fatal(err)
	}
	if !videos.Allows(GroupVideos) || videos.Allows(GroupAudios) {
		t.Fatal("video and audio settings must be independent")
	}
	if !slices.ContainsFunc(FileTypeOptions(), func(option Option) bool { return option.Value == GroupVideos }) {
		t.Fatal("missing video filter option")
	}
}
