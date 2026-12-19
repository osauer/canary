// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package futusim

// ProgramStatus is the program status OpenD reports in GetGlobalState and
// pushes when it changes. The values are OpenD's ProgramStatusType numbers.
type ProgramStatus int32

// The program statuses a [Server] can report.
const (
	ProgramStatusNone                 ProgramStatus = 0
	ProgramStatusLoaded               ProgramStatus = 1
	ProgramStatusLoging               ProgramStatus = 2
	ProgramStatusNeedPicVerifyCode    ProgramStatus = 3
	ProgramStatusNeedPhoneVerifyCode  ProgramStatus = 4
	ProgramStatusLoginFailed          ProgramStatus = 5
	ProgramStatusForceUpdate          ProgramStatus = 6
	ProgramStatusNessaryDataPreparing ProgramStatus = 7
	ProgramStatusNessaryDataMissing   ProgramStatus = 8
	ProgramStatusUnAgreeDisclaimer    ProgramStatus = 9
	ProgramStatusReady                ProgramStatus = 10
	ProgramStatusForceLogout          ProgramStatus = 11
	ProgramStatusDisclaimerPullFailed ProgramStatus = 12
)

// GatewayEvent is an event OpenD's gateway pushes, such as the account
// logging in elsewhere. The values are OpenD's GtwEventType numbers.
type GatewayEvent int32

// The gateway events a [Server] can push.
const (
	GatewayEventNone                GatewayEvent = 0
	GatewayEventLocalCfgLoadFailed  GatewayEvent = 1
	GatewayEventAPISvrRunFailed     GatewayEvent = 2
	GatewayEventForceUpdate         GatewayEvent = 3
	GatewayEventLoginFailed         GatewayEvent = 4
	GatewayEventUnAgreeDisclaimer   GatewayEvent = 5
	GatewayEventNetCfgMissing       GatewayEvent = 6
	GatewayEventKickedOut           GatewayEvent = 7
	GatewayEventLoginPwdChanged     GatewayEvent = 8
	GatewayEventBanLogin            GatewayEvent = 9
	GatewayEventNeedPicVerifyCode   GatewayEvent = 10
	GatewayEventNeedPhoneVerifyCode GatewayEvent = 11
	GatewayEventAppDataNotExist     GatewayEvent = 12
	GatewayEventNessaryDataMissing  GatewayEvent = 13
	GatewayEventTradePwdChanged     GatewayEvent = 14
	GatewayEventEnableDeviceLock    GatewayEvent = 15
)
