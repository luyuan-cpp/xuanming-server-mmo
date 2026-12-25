package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"shared/drainproof"
)

// 还能被 scene 找到的时候入口必须开着(否则 scene 会一直挑中本副本、一直挨拒);
// 注销之后才关入口,并等已经收下的存盘做完。
func TestStopServingLeavesDiscoveryBeforeClosingAdmission(t *testing.T) {
	admission := drainproof.New()
	finish, err := admission.Enter() // 一笔在途的存盘
	require.NoError(t, err)

	left := false
	err = stopServing(func() {
		require.False(t, admission.Closed(), "admission closed while the node was still discoverable")
		left = true
		time.AfterFunc(20*time.Millisecond, finish) // 入口关上之后才做完
	}, admission, 10*time.Second)

	require.NoError(t, err)
	require.True(t, left)
	require.True(t, admission.Closed())
	require.Zero(t, admission.Pending())
}

// 有请求卡住时到点放弃并报错,不把停机拖到被强杀。
func TestStopServingGivesUpOnStuckRequest(t *testing.T) {
	admission := drainproof.New()
	_, err := admission.Enter()
	require.NoError(t, err)
	require.ErrorIs(t, stopServing(func() {}, admission, 20*time.Millisecond), context.DeadlineExceeded)
}
