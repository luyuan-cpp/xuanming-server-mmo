package handler

import (
	scene "proto/scene"
	"robot/logic/gameobject"
)

func SceneClientPlayerCommonNotifySelfActorStateFlagsHandler(player *gameobject.Player, response *scene.SelfActorStateFlagsS2C) {
	player.NoteActionStateMask(response.GetActionStateMask())
}
