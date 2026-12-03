package onvif

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const fixtureRelayOutputsDevice = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
<s:Body><tds:GetRelayOutputsResponse>
<tds:RelayOutputs token="AlarmOut_0"><tt:Properties><tt:Mode>Bistable</tt:Mode><tt:DelayTime>PT10S</tt:DelayTime><tt:IdleState>open</tt:IdleState></tt:Properties></tds:RelayOutputs>
<tds:RelayOutputs token="WhiteLight_1"><tt:Properties><tt:Mode>Monostable</tt:Mode><tt:DelayTime>PT5S</tt:DelayTime><tt:IdleState>closed</tt:IdleState></tt:Properties></tds:RelayOutputs>
</tds:GetRelayOutputsResponse></s:Body>
</s:Envelope>`

const fixtureRelayOutputsDeviceIO = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tmd="http://www.onvif.org/ver10/deviceIO/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
<s:Body><tmd:GetRelayOutputsResponse>
<tmd:RelayOutputs token="Relay1"><tt:Properties><tt:Mode>Bistable</tt:Mode><tt:DelayTime>PT0S</tt:DelayTime><tt:IdleState>open</tt:IdleState></tt:Properties></tmd:RelayOutputs>
</tmd:GetRelayOutputsResponse></s:Body>
</s:Envelope>`

const fixtureRelaySetOK = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl">
<s:Body><tds:SetRelayOutputStateResponse/></s:Body>
</s:Envelope>`

const fixtureRelayNotSupported = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error">
<s:Body><s:Fault>
<s:Code><s:Value>s:Receiver</s:Value><s:Subcode><s:Value>ter:ActionNotSupported</s:Value></s:Subcode></s:Code>
<s:Reason><s:Text xml:lang="en">Optional Action Not Implemented</s:Text></s:Reason>
</s:Fault></s:Body>
</s:Envelope>`

const fixtureRelayBadToken = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error">
<s:Body><s:Fault>
<s:Code><s:Value>s:Sender</s:Value><s:Subcode><s:Value>ter:InvalidArgVal</s:Value></s:Subcode></s:Code>
<s:Reason><s:Text xml:lang="en">Unknown relay token</s:Text></s:Reason>
</s:Fault></s:Body>
</s:Envelope>`

const fixtureCapabilitiesWithDeviceIO = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
<s:Body><tds:GetCapabilitiesResponse><tds:Capabilities>
<tt:Device><tt:XAddr>http://192.168.1.110/onvif/device_service</tt:XAddr></tt:Device>
<tt:Extension><tt:DeviceIO><tt:XAddr>http://192.168.1.110/onvif/deviceio_service</tt:XAddr><tt:RelayOutputs>1</tt:RelayOutputs></tt:DeviceIO></tt:Extension>
</tds:Capabilities></tds:GetCapabilitiesResponse></s:Body>
</s:Envelope>`

// relayRequest is one SOAP request a fake camera received.
type relayRequest struct {
	path, action, body string
}

// relayCamera answers by request path and a marker in the body.
type relayCamera struct {
	mu   sync.Mutex
	seen []relayRequest
	// answer returns the response body and its HTTP status.
	answer func(r relayRequest) (string, int)
}

func (c *relayCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	req := relayRequest{path: r.URL.Path, action: r.Header.Get("SOAPAction"), body: string(b)}
	c.mu.Lock()
	c.seen = append(c.seen, req)
	c.mu.Unlock()
	body, status := c.answer(req)
	w.Header().Set("Content-Type", "application/soap+xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (c *relayCamera) requests() []relayRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]relayRequest(nil), c.seen...)
}

func newRelayCamera(t *testing.T, answer func(r relayRequest) (string, int)) (*relayCamera, *RelayClient) {
	t.Helper()
	cam := &relayCamera{answer: answer}
	srv := httptest.NewServer(cam)
	t.Cleanup(srv.Close)
	return cam, &RelayClient{XAddr: srv.URL + "/onvif/device_service", Username: "admin", Password: "pw"}
}

func TestRelayOutputsOnTheDeviceService(t *testing.T) {
	cam, rc := newRelayCamera(t, func(r relayRequest) (string, int) {
		if strings.Contains(r.body, "GetRelayOutputs") {
			return fixtureRelayOutputsDevice, http.StatusOK
		}
		return fixtureRelaySetOK, http.StatusOK
	})
	ctx := context.Background()

	outs, err := rc.GetRelayOutputs(ctx)
	require.NoError(t, err)
	require.Equal(t, []RelayOutput{
		{Token: "AlarmOut_0", Mode: "Bistable", IdleState: "open"},
		{Token: "WhiteLight_1", Mode: "Monostable", IdleState: "closed"},
	}, outs)
	require.False(t, rc.DeviceIO)

	require.NoError(t, rc.SetRelayOutputState(ctx, "AlarmOut_0", true))
	require.NoError(t, rc.SetRelayOutputState(ctx, "Alarm<Out>", false))

	seen := cam.requests()
	require.Len(t, seen, 3)
	require.Equal(t, "/onvif/device_service", seen[0].path)
	require.Equal(t, ActionGetRelayOutputs, seen[0].action)
	require.Contains(t, seen[0].body, `<tds:GetRelayOutputs/>`)
	require.Contains(t, seen[0].body, `xmlns:tds="http://www.onvif.org/ver10/device/wsdl"`)
	require.Contains(t, seen[0].body, "UsernameToken")
	require.NotContains(t, seen[0].body, ">pw<", "the password is sent as a digest")

	require.Equal(t, ActionSetRelayOutputState, seen[1].action)
	require.Contains(t, seen[1].body, `<tds:RelayOutputToken>AlarmOut_0</tds:RelayOutputToken>`)
	require.Contains(t, seen[1].body, `<tds:LogicalState>active</tds:LogicalState>`)
	require.Contains(t, seen[2].body, `<tds:RelayOutputToken>Alarm&lt;Out&gt;</tds:RelayOutputToken>`)
	require.Contains(t, seen[2].body, `<tds:LogicalState>inactive</tds:LogicalState>`)
}

func TestRelayOutputsFallBackToDeviceIO(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadRequest, http.StatusOK} {
		cam, rc := newRelayCamera(t, func(r relayRequest) (string, int) {
			switch {
			case strings.Contains(r.body, "GetCapabilities"):
				return fixtureCapabilitiesWithDeviceIO, http.StatusOK
			case r.path == "/onvif/device_service":
				// The device service does not have the relay calls.
				return fixtureRelayNotSupported, status
			case strings.Contains(r.body, "GetRelayOutputs"):
				return fixtureRelayOutputsDeviceIO, http.StatusOK
			}
			return fixtureRelaySetOK, http.StatusOK
		})
		ctx := context.Background()

		outs, err := rc.GetRelayOutputs(ctx)
		require.NoError(t, err)
		require.Equal(t, []RelayOutput{{Token: "Relay1", Mode: "Bistable", IdleState: "open"}}, outs)
		require.True(t, rc.DeviceIO, "the client remembers which service answered")

		require.NoError(t, rc.SetRelayOutputState(ctx, "Relay1", true))

		seen := cam.requests()
		require.Len(t, seen, 4, "device service, capabilities, DeviceIO, then DeviceIO directly")
		require.Equal(t, "/onvif/device_service", seen[0].path)
		require.Contains(t, seen[1].body, "GetCapabilities")
		// The camera reported 192.168.1.110; the address it was reached at is used.
		require.Equal(t, "/onvif/deviceio_service", seen[2].path)
		require.Equal(t, ActionDeviceIOGetRelayOutputs, seen[2].action)
		require.Contains(t, seen[2].body, `<tmd:GetRelayOutputs/>`)
		require.Contains(t, seen[2].body, `xmlns:tmd="http://www.onvif.org/ver10/deviceIO/wsdl"`)
		require.Equal(t, "/onvif/deviceio_service", seen[3].path)
		require.Equal(t, ActionDeviceIOSetRelayOutputState, seen[3].action)
		require.Contains(t, seen[3].body, `<tmd:RelayOutputToken>Relay1</tmd:RelayOutputToken>`)
		require.Contains(t, seen[3].body, `<tmd:LogicalState>active</tmd:LogicalState>`)
	}
}

func TestRelaySetFallsBackByItself(t *testing.T) {
	// A fresh client (the list was read on an earlier day) still finds
	// the service that has the call.
	cam, rc := newRelayCamera(t, func(r relayRequest) (string, int) {
		switch {
		case strings.Contains(r.body, "GetCapabilities"):
			return fixtureCapabilitiesWithDeviceIO, http.StatusOK
		case r.path == "/onvif/device_service":
			return fixtureRelayNotSupported, http.StatusInternalServerError
		}
		return fixtureRelaySetOK, http.StatusOK
	})
	require.NoError(t, rc.SetRelayOutputState(context.Background(), "Relay1", false))
	seen := cam.requests()
	require.Len(t, seen, 3)
	require.Contains(t, seen[2].body, `<tmd:LogicalState>inactive</tmd:LogicalState>`)
}

func TestRelayNotSupportedAnywhere(t *testing.T) {
	// Neither service has the call.
	_, rc := newRelayCamera(t, func(r relayRequest) (string, int) {
		if strings.Contains(r.body, "GetCapabilities") {
			return fixtureCapabilitiesWithDeviceIO, http.StatusOK
		}
		return fixtureRelayNotSupported, http.StatusInternalServerError
	})
	_, err := rc.GetRelayOutputs(context.Background())
	require.ErrorIs(t, err, ErrRelayNotSupported)

	// The device service does not have it and there is no DeviceIO service.
	_, rc = newRelayCamera(t, func(r relayRequest) (string, int) {
		if strings.Contains(r.body, "GetCapabilities") {
			return fixtureGetCapabilities, http.StatusOK
		}
		return fixtureRelayNotSupported, http.StatusInternalServerError
	})
	_, err = rc.GetRelayOutputs(context.Background())
	require.ErrorIs(t, err, ErrRelayNotSupported)
	require.ErrorIs(t, rc.SetRelayOutputState(context.Background(), "x", true), ErrRelayNotSupported)
}

func TestRelayFaultsAndFailures(t *testing.T) {
	// A fault about this request is returned; DeviceIO is not tried.
	cam, rc := newRelayCamera(t, func(relayRequest) (string, int) {
		return fixtureRelayBadToken, http.StatusInternalServerError
	})
	err := rc.SetRelayOutputState(context.Background(), "nope", true)
	var fault *SOAPFault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "Unknown relay token", fault.Reason)
	require.Len(t, cam.requests(), 1)

	// Rejected credentials.
	cam, rc = newRelayCamera(t, func(relayRequest) (string, int) { return "", http.StatusUnauthorized })
	_, err = rc.GetRelayOutputs(context.Background())
	require.ErrorContains(t, err, "authentication required")
	require.Len(t, cam.requests(), 1)

	// Something that is not SOAP.
	_, rc = newRelayCamera(t, func(relayRequest) (string, int) { return "<html>hello", http.StatusOK })
	_, err = rc.GetRelayOutputs(context.Background())
	require.ErrorContains(t, err, "decode response")

	// No address, no token.
	_, err = (&RelayClient{}).GetRelayOutputs(context.Background())
	require.Error(t, err)
	require.Error(t, rc.SetRelayOutputState(context.Background(), "", true))

	// A camera with no relays answers with an empty list.
	_, rc = newRelayCamera(t, func(relayRequest) (string, int) {
		return `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Body><tds:GetRelayOutputsResponse/></s:Body></s:Envelope>`, http.StatusOK
	})
	outs, err := rc.GetRelayOutputs(context.Background())
	require.NoError(t, err)
	require.Empty(t, outs)
}

func TestPTZSetPresetAt(t *testing.T) {
	srv, bodies := fixtureServer(t, map[string]string{"SetPreset": fixtureSetPreset})
	pc := &PTZClient{XAddr: srv.URL, Username: "admin", Password: "pw"}

	tok, err := pc.SetPresetAt(context.Background(), "Profile000", "Preset003", "Raikada return")
	require.NoError(t, err)
	require.Equal(t, "Preset003", tok)
	require.Contains(t, (*bodies)[0], "<tptz:PresetName>Raikada return</tptz:PresetName>")
	require.Contains(t, (*bodies)[0], "<tptz:PresetToken>Preset003</tptz:PresetToken>")

	// A new preset carries no token.
	_, err = pc.SetPreset(context.Background(), "Profile000", "Porch")
	require.NoError(t, err)
	require.NotContains(t, (*bodies)[1], "PresetToken>")

	_, err = pc.SetPresetAt(context.Background(), "Profile000", "", "x")
	require.Error(t, err)

	// A camera that answers without naming the token: the one given.
	srv, _ = fixtureServer(t, map[string]string{"SetPreset": fixturePTZOK})
	pc = &PTZClient{XAddr: srv.URL}
	tok, err = pc.SetPresetAt(context.Background(), "Profile000", "Preset007", "Raikada return")
	require.NoError(t, err)
	require.Equal(t, "Preset007", tok)

	// A fault is an error, not an empty token.
	srv, _ = fixtureServer(t, map[string]string{"SetPreset": fixtureRelayBadToken})
	pc = &PTZClient{XAddr: srv.URL}
	_, err = pc.SetPresetAt(context.Background(), "Profile000", "Preset007", "Raikada return")
	require.Error(t, err)
}
