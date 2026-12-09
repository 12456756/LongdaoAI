//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHappyWanReferenceVideoRequestConversion(t *testing.T) {
	r, err := ParseOpenAIVideoRequest([]byte(`{"model":"happywan","seconds":5,"resolution":"720p","fps":30,"generate_audio":false,"metadata":{"content":[
		{"type":"text","text":"Use the motion from video 1"},
		{"type":"video_url","role":"reference_video","video_url":{"url":"https://media.example.com/a.mp4"}},
		{"type":"image_url","role":"reference_image","image_url":{"url":"https://media.example.com/b.png"}},
		{"type":"video_url","role":"reference_video","video_url":{"url":"https://media.example.com/c.mp4"}}
	]}}`), "application/json")
	require.NoError(t, err)
	params, images, err := (&OpenAIGatewayService{}).managedVideoParams(r, "happywan", VideoOperationVideo, VideoProtocolHappyWan)
	require.NoError(t, err)
	require.Empty(t, images)
	body, err := happyWanBody("happywan", params)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"happywan","input":{"prompt":"Use the motion from video 1","media":[
		{"type":"reference_video","url":"https://media.example.com/a.mp4"},
		{"type":"reference_image","url":"https://media.example.com/b.png"},
		{"type":"reference_video","url":"https://media.example.com/c.mp4"}
	]},"parameters":{"reference_task_type":"reference","resolution":"720P","duration":5,"audio":false,"output_format":"mp4"}}`, string(body))
}

func TestHappyWanFeeUsesActualFractionalOutputSeconds(t *testing.T) {
	b := &VideoBillingSnapshot{Seconds: 5, Resolution: "720p", Cost: CostBreakdown{ActualCost: 1, TotalCost: 2}}
	var usage happyWanUsage
	require.NoError(t, json.Unmarshal([]byte(`{"video_count":1,"duration":13.5,"input_video_duration":10,"output_video_duration":3.5,"SR":720}`), &usage))
	cost, _, err := happyWanSettledCost(b, &usage)
	require.NoError(t, err)
	require.InDelta(t, 0.7, cost.ActualCost, 1e-9)
	require.InDelta(t, 1.4, cost.TotalCost, 1e-9)
	usage.Resolution = 480
	_, _, err = happyWanSettledCost(b, &usage)
	require.ErrorContains(t, err, "SR=480")
}
