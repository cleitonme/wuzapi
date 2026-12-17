package main

import (
	"encoding/json"
	"errors"
	"strings"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	buttonFlowMixed       = "mixed"
	buttonFlowPaymentInfo = "payment_info"
	buttonFlowInAppSignup = "inapp_signup"
)

type copySignupParams struct {
	SignupID              string `json:"signup_id"`
	SubscriptionTimestamp int64  `json:"subscription_timestamp"`
	PromoCode             string `json:"promo_code"`
}

func buildCopySignupParamsJSON(code string, timestamp int64) (string, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", errors.New("copy button requires copy_code or ButtonCopy")
	}

	params, err := json.Marshal(copySignupParams{
		SignupID:              "promo_" + strings.ToLower(code),
		SubscriptionTimestamp: timestamp,
		PromoCode:             code,
	})
	if err != nil {
		return "", err
	}
	return string(params), nil
}

func buildButtonsBizNode(flowName string) []waBinary.Node {
	nativeFlowAttrs := waBinary.Attrs{"name": flowName}
	if flowName == buttonFlowMixed {
		nativeFlowAttrs["v"] = "9"
	}

	return []waBinary.Node{{
		Tag: "biz",
		Content: []waBinary.Node{{
			Tag:   "interactive",
			Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
			Content: []waBinary.Node{{
				Tag:   "native_flow",
				Attrs: nativeFlowAttrs,
			}},
		}},
	}}
}

func buildButtonsNativeFlowMessage(nativeBtns []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton, messageParamsJSON string) *waE2E.InteractiveMessage_NativeFlowMessage {
	nativeFlowMsg := &waE2E.InteractiveMessage_NativeFlowMessage{
		Buttons:        nativeBtns,
		MessageVersion: proto.Int32(1),
	}
	if messageParamsJSON != "" {
		nativeFlowMsg.MessageParamsJSON = proto.String(messageParamsJSON)
	}
	return nativeFlowMsg
}
