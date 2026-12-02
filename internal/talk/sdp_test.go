package talk

import (
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/sdp"
	"github.com/stretchr/testify/require"
)

// What an Amcrest AD410 can answer: a back channel that also lists AAC
// without the configuration the RTSP library insists on.
const ad410 = "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=Media Server\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\n" +
	"m=video 0 RTP/AVP 96\r\na=control:trackID=0\r\na=rtpmap:96 H264/90000\r\n" +
	"a=fmtp:96 packetization-mode=1;profile-level-id=64001F;sprop-parameter-sets=Z2QAH6w0yAUAW/8BagICAoAAAfQAAGGoQgA=,aO48MAA=\r\na=recvonly\r\n" +
	"m=audio 0 RTP/AVP 97\r\na=control:trackID=1\r\na=rtpmap:97 MPEG4-GENERIC/8000\r\n" +
	"a=fmtp:97 streamtype=5;profile-level-id=1;mode=AAC-hbr;sizelength=13;indexlength=3;indexdeltalength=3;config=1588\r\na=recvonly\r\n" +
	"m=audio 0 RTP/AVP 8 0 97 98\r\na=control:trackID=5\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:97 MPEG4-GENERIC/8000\r\na=rtpmap:98 PCMA/16000\r\na=sendonly\r\n"

func parse(t *testing.T, body []byte) (*description.Session, error) {
	t.Helper()
	var raw sdp.SessionDescription
	require.NoError(t, raw.Unmarshal(body))
	var desc description.Session
	return &desc, desc.Unmarshal(&raw)
}

func TestBackChannelIsTrimmedToG711(t *testing.T) {
	_, err := parse(t, []byte(ad410))
	require.Error(t, err, "the library refuses the description as the camera sends it")

	trimmed := backChannelOnly([]byte(ad410))
	desc, err := parse(t, trimmed)
	require.NoError(t, err)
	medi, forma := findBackChannel(desc)
	require.NotNil(t, medi)
	require.Equal(t, 8000, forma.SampleRate)
	require.False(t, forma.MULaw)

	text := string(trimmed)
	require.Contains(t, text, "m=audio 0 RTP/AVP 8 0 98\r\n")
	require.Contains(t, text, "s=Media Server\r\n", "what describes the session stays")
	require.NotContains(t, text, "MPEG4-GENERIC")
	require.NotContains(t, text, "m=video")
	require.Contains(t, text, "m=audio 0 RTP/AVP 0\r\na=control:trackID=0\r\n", "other medias keep their place")
}

func TestOtherDescriptionsAreUntouched(t *testing.T) {
	for _, body := range []string{
		"",
		"v=0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=recvonly\r\n",
		"v=0\nm=audio 0 RTP/AVP 8\na=sendonly\n",
		"v=0\r\nm=audio 0 RTP/AVP 97\r\na=rtpmap:97 MPEG4-GENERIC/8000\r\na=sendonly\r\n",
	} {
		require.Equal(t, body, string(backChannelOnly([]byte(body))))
	}
}
