package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

var nightFeatures = append([]string{transcode.WorkerFeatureNightMode, transcode.WorkerFeaturePlaybackRate,
	transcode.WorkerFeatureAudioDolbyEncode}, allWorkerFeatures...)

func nightFile(video, audio string) media.File {
	f := media.File{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: "/media/film.mkv", Container: strPtr("matroska"),
		ResolutionW: ip(1920), ResolutionH: ip(1080)}
	if video != "" {
		f.VideoCodec = strPtr(video)
	}
	if audio != "" {
		f.AudioCodec = strPtr(audio)
		f.AudioStreams = []byte(`[{"index":1,"codec":"` + audio + `","channels":6}]`)
	}
	return f
}

func startData(t *testing.T, rec *httptest.ResponseRecorder) transcodeStartResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data transcodeStartResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Data
}

// Night mode filters decoded sound, so it beats every copy and every receiver
// encode, leaves the picture alone where it can, and never claims to be on
// when it isn't.
func TestStart_NightMode(t *testing.T) {
	const receiver = "videoDecoder=h264:vp9,audioDecoder=aac:ac3,protocols=ts:mkv,maxAudioChannels=6,audioPassthrough=ac3:eac3:truehd"
	for _, tc := range []struct {
		name         string
		video, audio string
		features     []string
		copyVideo    bool
		wantNight    bool
		wantCopy     bool   // the picture
		wantAudio    string // job AudioCodec
	}{
		{"remux keeps the picture", "h264", "ac3", nightFeatures, true, true, true, "aac"},
		{"beats a receiver encode", "h264", "truehd", nightFeatures, true, true, true, "aac"},
		{"re-encode too", "vc1", "ac3", nightFeatures, false, true, false, "aac"},
		{"VP9 can't be repackaged, so it is re-encoded", "vp9", "ac3", nightFeatures, true, true, false, "aac"},
		{"old fleet: plays as before", "h264", "ac3", allWorkerFeatures, true, false, true, "copy"},
		{"silent film: nothing to filter", "h264", "", nightFeatures, true, false, true, "aac"},
		{"music is left alone", "", "aac", nightFeatures, false, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := nightFile(tc.video, tc.audio)
			h, store := newStartHandler(t, file)
			registerWorker(t, store, tc.features)
			resp := startData(t, startAs(t, h, file.MediaItemID, uuid.New(), "192.0.2.10:1", receiver,
				transcodeStartRequest{VideoCopy: tc.copyVideo, NightMode: true}))
			job := drainJob(t, store)
			if resp.NightMode != tc.wantNight || job.NightMode != tc.wantNight {
				t.Fatalf("night mode: response %v, job %v, want %v", resp.NightMode, job.NightMode, tc.wantNight)
			}
			if tc.video == "" {
				return
			}
			if (job.Encoder == "copy") != tc.wantCopy {
				t.Errorf("encoder %q, want copy=%v", job.Encoder, tc.wantCopy)
			}
			if job.AudioCodec != tc.wantAudio {
				t.Errorf("job audio %q, want %q", job.AudioCodec, tc.wantAudio)
			}
			if !tc.wantNight {
				return
			}
			if job.AudioChannels != 2 || job.AudioPassthrough {
				t.Errorf("%d channels, passthrough=%v, want plain stereo", job.AudioChannels, job.AudioPassthrough)
			}
			s := onlySession(t, store)
			if len(s.TranscodeReasons) == 0 || s.TranscodeReasons[0] != "Night mode" {
				t.Errorf("Now Playing reasons %v, want Night mode first", s.TranscodeReasons)
			}
			if strings.Contains(strings.Join(s.TranscodeReasons, "|"), "equested") {
				t.Errorf("reasons %v still say the client asked for it", s.TranscodeReasons)
			}
		})
	}
}

func TestDecision_NightMode(t *testing.T) {
	const caps = "videoDecoder=h264:vp9,audioDecoder=aac:ac3,protocols=mkv:mp4,maxAudioChannels=6"
	for _, tc := range []struct {
		name, video, audio string
		night              bool
		features           []string
		want               string
		wantNight          bool
	}{
		{"off: direct play", "h264", "ac3", false, nightFeatures, "directPlay", false},
		{"on: remuxed", "h264", "ac3", true, nightFeatures, "directStream", true},
		{"on, VP9: transcoded", "vp9", "ac3", true, nightFeatures, "transcode", true},
		{"on, already a transcode", "vc1", "ac3", true, nightFeatures, "transcode", true},
		{"old fleet: direct play, not claimed", "h264", "ac3", true, allWorkerFeatures, "directPlay", false},
		{"silent film: direct play, not claimed", "h264", "", true, nightFeatures, "directPlay", false},
		{"music: direct play, not claimed", "", "aac", true, nightFeatures, "directPlay", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := nightFile(tc.video, tc.audio)
			h, store := newStartHandler(t, file)
			registerWorker(t, store, tc.features)
			body, _ := json.Marshal(map[string]any{"night_mode": tc.night})
			req := withClaims(withChiParam(httptest.NewRequest("POST", "/", bytes.NewReader(body)), "id", file.MediaItemID.String()))
			req.Header.Set("X-Client-Capabilities", caps)
			rec := httptest.NewRecorder()
			h.Decision(rec, req)
			var resp struct {
				Data playbackDecisionResponse `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("status %d (%v): %s", rec.Code, err, rec.Body.String())
			}
			if resp.Data.Decision != tc.want || resp.Data.NightMode != tc.wantNight {
				t.Errorf("got %s night=%v, want %s night=%v", resp.Data.Decision, resp.Data.NightMode, tc.want, tc.wantNight)
			}
		})
	}
}

func TestStart_PlaybackRate(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name     string
		rate     *float64
		features []string
		want     float64
	}{
		{"not sent", nil, nightFeatures, 0},
		{"1.5x", f(1.5), nightFeatures, 1.5},
		{"held to the maximum", f(8), nightFeatures, transcode.MaxPlaybackRate},
		{"normal speed needs nothing", f(1), nightFeatures, 0},
		{"slower needs nothing", f(0.5), nightFeatures, 0},
		{"old fleet: not claimed", f(2), allWorkerFeatures, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := nightFile("h264", "ac3")
			h, store := newStartHandler(t, file)
			registerWorker(t, store, tc.features)
			resp := startData(t, startAs(t, h, file.MediaItemID, uuid.New(), "192.0.2.10:1", "",
				transcodeStartRequest{VideoCopy: true, PlaybackRate: tc.rate}))
			if job := drainJob(t, store); resp.PlaybackRate != tc.want || job.PlaybackRate != tc.want {
				t.Errorf("response %v, job %v, want %v", resp.PlaybackRate, job.PlaybackRate, tc.want)
			}
		})
	}
}

// An adaptive ladder's rungs run as jobs of their own, started later from the
// parent session: each must carry both settings.
func TestStart_NightModeAndPlaybackRate_ReachEveryRung(t *testing.T) {
	file := nightFile("vc1", "ac3")
	duration := int64(3_600_000)
	file.DurationMS = &duration
	h, store := newStartHandler(t, file)
	h.cfg.TranscodeABR = true
	registerWorker(t, store, nightFeatures)
	rate := 1.5
	resp := startData(t, startAs(t, h, file.MediaItemID, uuid.New(), "192.0.2.10:1", "",
		transcodeStartRequest{NightMode: true, PlaybackRate: &rate}))
	if !resp.FullTimeline || !resp.NightMode || resp.PlaybackRate != rate {
		t.Fatalf("ladder response %+v", resp)
	}
	parent := onlySession(t, store)
	if !parent.ABR || len(parent.ABRRenditions) < 2 {
		t.Fatalf("no ladder: %+v", parent)
	}
	rung := parent.ABRRenditions[1]
	h.ensureRungChild(context.Background(), &parent, rung, abrChildID(parent.ID, rung.Label), 0, false)
	job := drainJob(t, store)
	if !job.NightMode || job.PlaybackRate != rate || job.AudioCodec != "aac" || job.AudioChannels != 2 {
		t.Errorf("rung job night=%v rate=%v audio=%s/%d", job.NightMode, job.PlaybackRate, job.AudioCodec, job.AudioChannels)
	}
}
