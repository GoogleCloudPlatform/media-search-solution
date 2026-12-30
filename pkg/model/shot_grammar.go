// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package model

import "slices"

// ShotGrammarVocabVersion identifies the controlled vocabulary used for shot
// size, camera angle, and camera movement values.
// Terms are sourced from the MovieLabs Creative Vocabulary v1.0
// (https://mc.movielabs.com/), licensed under CC BY 4.0. See NOTICE.
const ShotGrammarVocabVersion = "movielabs-creative-vocabulary-1.0"

var (
	shotSizeValues = []string{
		"Establishing Shot",
		"Extreme Wide Shot",
		"Wide Shot",
		"Full Shot",
		"Medium Wide Shot",
		"Cowboy Shot",
		"Medium Shot",
		"Medium Close-Up Shot",
		"Close-Up Shot",
		"Extreme Close-Up Shot",
		"Macro Shot",
	}

	cameraAngleValues = []string{
		"Overhead Shot",
		"High Angle",
		"Eye Level",
		"Shoulder Level",
		"Low Angle",
		"Hip Level",
		"Knee Level",
		"Ground Level",
		"Worm's Eye View",
		"Dutch Angle",
	}

	cameraMovementValues = []string{
		"Static Shot",
		"Static Handheld Shot",
		"Pan",
		"Whip Pan",
		"Tilt",
		"Push In",
		"Pull Out",
		"Tracking Shot",
		"Dolly Shot",
		"Crab Shot",
		"Arc Shot",
		"Orbiting Shot",
		"Zoom Shot",
		"Dolly Zoom",
		"Vertigo Shot",
		"Handheld Shot",
		"Steadicam Shot",
		"Boom Shot",
		"Jib Shot",
		"Crane Shot",
		"Pedestal Shot",
		"Camera Roll",
		"Aerial Shot",
		"Helicopter Shot",
		"Drone Shot",
	}

	shotSizeSet       = newStringSet(shotSizeValues)
	cameraAngleSet    = newStringSet(cameraAngleValues)
	cameraMovementSet = newStringSet(cameraMovementValues)
)

func newStringSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}

// ShotSizeValues returns a fresh copy of the allowed shot size terms.
func ShotSizeValues() []string {
	return slices.Clone(shotSizeValues)
}

// CameraAngleValues returns a fresh copy of the allowed camera angle terms.
func CameraAngleValues() []string {
	return slices.Clone(cameraAngleValues)
}

// CameraMovementValues returns a fresh copy of the allowed camera movement terms.
func CameraMovementValues() []string {
	return slices.Clone(cameraMovementValues)
}

// IsValidShotSize reports whether v is a recognized shot size term.
func IsValidShotSize(v string) bool {
	_, ok := shotSizeSet[v]
	return ok
}

// IsValidCameraAngle reports whether v is a recognized camera angle term.
func IsValidCameraAngle(v string) bool {
	_, ok := cameraAngleSet[v]
	return ok
}

// IsValidCameraMovement reports whether v is a recognized camera movement term.
func IsValidCameraMovement(v string) bool {
	_, ok := cameraMovementSet[v]
	return ok
}
