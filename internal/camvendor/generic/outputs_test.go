package generic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/camvendor"
)

func relayList(tokens ...string) string {
	var b strings.Builder
	b.WriteString(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tds:GetRelayOutputsResponse>`)
	for _, tok := range tokens {
		b.WriteString(`<tds:RelayOutputs token="` + tok + `"><tt:Properties><tt:Mode>Bistable</tt:Mode><tt:IdleState>open</tt:IdleState></tt:Properties></tds:RelayOutputs>`)
	}
	b.WriteString(`</tds:GetRelayOutputsResponse></s:Body></s:Envelope>`)
	return b.String()
}

const relayFaultNotSupported = `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error"><s:Body><s:Fault>` +
	`<s:Code><s:Value>s:Receiver</s:Value><s:Subcode><s:Value>ter:ActionNotSupported</s:Value></s:Subcode></s:Code>` +
	`<s:Reason><s:Text>Not supported</s:Text></s:Reason></s:Fault></s:Body></s:Envelope>`

// onvifCamera answers every SOAP request with what answer returns.
type onvifCamera struct {
	mu     sync.Mutex
	bodies []string
	answer func(body string) (string, int)
}

func (c *onvifCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, string(b))
	c.mu.Unlock()
	body, status := c.answer(string(b))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func onvifCam(t *testing.T, answer func(body string) (string, int)) (*onvifCamera, camvendor.Camera) {
	t.Helper()
	c := &onvifCamera{answer: answer}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return c, camvendor.Camera{
		ID: "cam", OnvifXAddr: srv.URL + "/onvif/device_service",
		Credentials: func(context.Context) (string, string, error) { return "admin", "s3cret", nil },
	}
}

func TestRelayNamingRule(t *testing.T) {
	cases := []struct {
		tokens []string
		want   []camvendor.Output
	}{
		{[]string{"AlarmOut_0"}, []camvendor.Output{{Kind: camvendor.OutputSiren, Via: "onvif", Token: "AlarmOut_0"}}},
		{[]string{"WhiteLight"}, []camvendor.Output{{Kind: camvendor.OutputLight, Via: "onvif", Token: "WhiteLight"}}},
		{[]string{"FloodLAMP", "Relay1", "Relay2"}, []camvendor.Output{
			{Kind: camvendor.OutputSiren, Via: "onvif", Token: "Relay1"},
			{Kind: camvendor.OutputLight, Via: "onvif", Token: "FloodLAMP"},
		}},
		{[]string{"Relay1", "status_led", "light2"}, []camvendor.Output{
			{Kind: camvendor.OutputSiren, Via: "onvif", Token: "Relay1"},
			{Kind: camvendor.OutputLight, Via: "onvif", Token: "status_led"},
		}},
	}
	for _, tc := range cases {
		_, cam := onvifCam(t, func(string) (string, int) { return relayList(tc.tokens...), http.StatusOK })
		got, err := (&Driver{}).ProbeOutputs(context.Background(), cam)
		require.NoError(t, err, tc.tokens)
		require.Equal(t, tc.want, got, tc.tokens)
	}
}

func TestRelayOutputsNotOffered(t *testing.T) {
	// A camera that was not added through ONVIF.
	_, err := (&Driver{}).ProbeOutputs(context.Background(), camvendor.Camera{ID: "cam"})
	require.ErrorIs(t, err, camvendor.ErrUnsupported)
	require.ErrorIs(t, (&Driver{}).SetOutput(context.Background(), camvendor.Camera{}, camvendor.Output{Kind: camvendor.OutputSiren, Token: "x"}, true), camvendor.ErrUnsupported)

	// No relays.
	_, cam := onvifCam(t, func(string) (string, int) { return relayList(), http.StatusOK })
	_, err = (&Driver{}).ProbeOutputs(context.Background(), cam)
	require.ErrorIs(t, err, camvendor.ErrUnsupported)

	// The calls are on neither service.
	_, cam = onvifCam(t, func(body string) (string, int) {
		if strings.Contains(body, "GetCapabilities") {
			// No DeviceIO service.
			return `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Body><tds:GetCapabilitiesResponse><tds:Capabilities/></tds:GetCapabilitiesResponse></s:Body></s:Envelope>`, http.StatusOK
		}
		return relayFaultNotSupported, http.StatusInternalServerError
	})
	_, err = (&Driver{}).ProbeOutputs(context.Background(), cam)
	require.ErrorIs(t, err, camvendor.ErrUnsupported)

	// An output with no token cannot be switched.
	require.ErrorIs(t, (&Driver{}).SetOutput(context.Background(), cam, camvendor.Output{Kind: camvendor.OutputSiren}, true), camvendor.ErrUnsupported)
}

func TestRelaySwitchAndSafeErrors(t *testing.T) {
	rec, cam := onvifCam(t, func(string) (string, int) {
		return `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body/></s:Envelope>`, http.StatusOK
	})
	out := camvendor.Output{Kind: camvendor.OutputSiren, Via: "onvif", Token: "AlarmOut_0"}
	require.NoError(t, (&Driver{}).SetOutput(context.Background(), cam, out, true))
	require.NoError(t, (&Driver{}).SetOutput(context.Background(), cam, out, false))
	require.Len(t, rec.bodies, 2)
	require.Contains(t, rec.bodies[0], "<tds:RelayOutputToken>AlarmOut_0</tds:RelayOutputToken>")
	require.Contains(t, rec.bodies[0], "<tds:LogicalState>active</tds:LogicalState>")
	require.Contains(t, rec.bodies[1], "<tds:LogicalState>inactive</tds:LogicalState>")
	require.Contains(t, rec.bodies[0], "<wsse:Username>admin</wsse:Username>")
	require.NotContains(t, rec.bodies[0], "s3cret")

	// Rejected credentials.
	_, cam = onvifCam(t, func(string) (string, int) { return "", http.StatusUnauthorized })
	_, err := (&Driver{}).ProbeOutputs(context.Background(), cam)
	require.ErrorContains(t, err, "rejected the recorder's username or password")
	require.NotErrorIs(t, err, camvendor.ErrUnsupported)

	// A camera that is not there: the error names no address.
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := gone.URL
	gone.Close()
	cam.OnvifXAddr = addr + "/onvif/device_service"
	err = (&Driver{}).SetOutput(context.Background(), cam, out, true)
	require.EqualError(t, err, "the camera did not answer over ONVIF")
	require.NotContains(t, err.Error(), strings.TrimPrefix(addr, "http://"))
}
