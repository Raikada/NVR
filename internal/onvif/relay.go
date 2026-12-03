// Package onvif: relay outputs (the terminals a camera switches a
// siren, a light or a door strike with).
//
// Two ONVIF services offer the same two calls. Older cameras answer
// on the device service; newer ones only on the DeviceIO service. The
// client asks the device service first and moves to DeviceIO when the
// camera says the call is not supported there.
package onvif

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Relay namespaces and actions.
const (
	NSDeviceIO = "http://www.onvif.org/ver10/deviceIO/wsdl"

	ActionGetRelayOutputs     = "http://www.onvif.org/ver10/device/wsdl/GetRelayOutputs"
	ActionSetRelayOutputState = "http://www.onvif.org/ver10/device/wsdl/SetRelayOutputState"

	ActionDeviceIOGetRelayOutputs     = NSDeviceIO + "/GetRelayOutputs"
	ActionDeviceIOSetRelayOutputState = NSDeviceIO + "/SetRelayOutputState"
)

// ErrRelayNotSupported means the camera offers relay outputs on
// neither service.
var ErrRelayNotSupported = errors.New("the camera does not offer relay outputs over ONVIF")

// RelayOutput is one relay output of a camera.
type RelayOutput struct {
	Token string
	// Mode is Bistable (stays as set) or Monostable (falls back by
	// itself after the camera's delay time).
	Mode string
	// IdleState is the contact's resting position: open or closed.
	IdleState string
}

// RelayClient lists and switches a camera's relay outputs.
type RelayClient struct {
	// XAddr is the camera's device service address.
	XAddr    string
	Username string
	Password string
	// DeviceIO makes the client use the DeviceIO service without
	// asking the device service first. The client sets it itself once
	// the device service has said it does not have the calls.
	DeviceIO bool

	HTTPClient *http.Client
	Now        func() time.Time
	NewNonce   func() string

	// ioXAddr is the DeviceIO service address, once it has been asked for.
	ioXAddr string
}

func (c *RelayClient) device(xaddr string) *DeviceClient {
	return &DeviceClient{
		XAddr: xaddr, Username: c.Username, Password: c.Password,
		HTTPClient: c.HTTPClient, Now: c.Now, NewNonce: c.NewNonce,
	}
}

// relayNotSupported reports whether a response is a SOAP fault saying
// the camera does not have the call (as opposed to refusing this
// request, which a second service would refuse too).
func relayNotSupported(body []byte) bool {
	if parseSOAPFault(body) == nil {
		return false
	}
	low := strings.ToLower(string(body))
	for _, mark := range []string{"actionnotsupported", "not supported", "notsupported", "not implemented", "unknownaction"} {
		if strings.Contains(low, mark) {
			return true
		}
	}
	return false
}

// call sends one request to one service. notSupported is true when the
// camera answered that the service does not have the call.
func (c *RelayClient) call(ctx context.Context, xaddr, action, envelope string) (body []byte, notSupported bool, err error) {
	body, err = c.device(xaddr).do(ctx, action, []byte(envelope))
	if relayNotSupported(body) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if f := parseSOAPFault(body); f != nil {
		return nil, false, f
	}
	return body, false, nil
}

// deviceIOXAddr asks the camera where its DeviceIO service is.
func (c *RelayClient) deviceIOXAddr(ctx context.Context) (string, error) {
	if c.ioXAddr != "" {
		return c.ioXAddr, nil
	}
	dc := c.device(c.XAddr)
	envelope := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<s:Envelope xmlns:s="` + NSEnvelope + `" xmlns:tds="` + NSDevice + `">` +
		`<s:Header>` + dc.buildAuthHeader() + `</s:Header>` +
		`<s:Body><tds:GetCapabilities><tds:Category>All</tds:Category></tds:GetCapabilities></s:Body>` +
		`</s:Envelope>`
	body, err := dc.do(ctx, ActionGetCapabilities, []byte(envelope))
	if err != nil {
		return "", err
	}
	var env struct {
		XMLName xml.Name `xml:"Envelope"`
		Body    struct {
			Response struct {
				Capabilities struct {
					Extension struct {
						DeviceIO struct {
							XAddr string `xml:"XAddr"`
						} `xml:"DeviceIO"`
					} `xml:"Extension"`
				} `xml:"Capabilities"`
			} `xml:"GetCapabilitiesResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(body, &env); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if f := parseSOAPFault(body); f != nil {
		return "", f
	}
	xaddr := strings.TrimSpace(env.Body.Response.Capabilities.Extension.DeviceIO.XAddr)
	if xaddr == "" {
		return "", ErrRelayNotSupported
	}
	// A camera behind NAT reports its own idea of its address.
	c.ioXAddr = rebaseXAddr(xaddr, c.XAddr)
	return c.ioXAddr, nil
}

// do sends a relay call to the device service, then to the DeviceIO
// service when the device service does not have it. build makes the
// envelope for a namespace prefix and its URI.
func (c *RelayClient) do(ctx context.Context, deviceAction, ioAction string, build func(prefix, ns string) string) ([]byte, error) {
	if c.XAddr == "" {
		return nil, fmt.Errorf("xaddr is required")
	}
	if !c.DeviceIO {
		body, notSupported, err := c.call(ctx, c.XAddr, deviceAction, build("tds", NSDevice))
		if err != nil {
			return nil, err
		}
		if !notSupported {
			return body, nil
		}
	}
	xaddr, err := c.deviceIOXAddr(ctx)
	if err != nil {
		return nil, err
	}
	body, notSupported, err := c.call(ctx, xaddr, ioAction, build("tmd", NSDeviceIO))
	if err != nil {
		return nil, err
	}
	if notSupported {
		return nil, ErrRelayNotSupported
	}
	c.DeviceIO = true
	return body, nil
}

func (c *RelayClient) envelope(prefix, ns, inner string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<s:Envelope xmlns:s="` + NSEnvelope + `" xmlns:` + prefix + `="` + ns + `">` +
		`<s:Header>` + c.device(c.XAddr).buildAuthHeader() + `</s:Header>` +
		`<s:Body>` + inner + `</s:Body>` +
		`</s:Envelope>`
}

// GetRelayOutputs lists the camera's relay outputs. It returns
// ErrRelayNotSupported when the camera has the call on neither service.
func (c *RelayClient) GetRelayOutputs(ctx context.Context) ([]RelayOutput, error) {
	body, err := c.do(ctx, ActionGetRelayOutputs, ActionDeviceIOGetRelayOutputs, func(prefix, ns string) string {
		return c.envelope(prefix, ns, `<`+prefix+`:GetRelayOutputs/>`)
	})
	if err != nil {
		return nil, err
	}
	var env struct {
		XMLName xml.Name `xml:"Envelope"`
		Body    struct {
			Response struct {
				Outputs []struct {
					Token      string `xml:"token,attr"`
					Properties struct {
						Mode      string `xml:"Mode"`
						IdleState string `xml:"IdleState"`
					} `xml:"Properties"`
				} `xml:"RelayOutputs"`
			} `xml:"GetRelayOutputsResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	out := make([]RelayOutput, 0, len(env.Body.Response.Outputs))
	for _, o := range env.Body.Response.Outputs {
		if token := strings.TrimSpace(o.Token); token != "" {
			out = append(out, RelayOutput{
				Token: token, Mode: strings.TrimSpace(o.Properties.Mode), IdleState: strings.TrimSpace(o.Properties.IdleState),
			})
		}
	}
	return out, nil
}

// SetRelayOutputState switches one relay output: active is the state
// that is not its idle state.
func (c *RelayClient) SetRelayOutputState(ctx context.Context, token string, active bool) error {
	if token == "" {
		return fmt.Errorf("relay output token is required")
	}
	state := "inactive"
	if active {
		state = "active"
	}
	_, err := c.do(ctx, ActionSetRelayOutputState, ActionDeviceIOSetRelayOutputState, func(prefix, ns string) string {
		return c.envelope(prefix, ns,
			`<`+prefix+`:SetRelayOutputState>`+
				`<`+prefix+`:RelayOutputToken>`+xmlEscape(token)+`</`+prefix+`:RelayOutputToken>`+
				`<`+prefix+`:LogicalState>`+state+`</`+prefix+`:LogicalState>`+
				`</`+prefix+`:SetRelayOutputState>`)
	})
	return err
}
