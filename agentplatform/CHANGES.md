## [0.21.0](https://github.com/googleapis/google-cloud-go/releases/tag/agentplatform%2Fv0.21.0) (2026-05-27)

### Features

* Add ListSkills and DeleteSkill methods in Vertex AI Skill Registry SDK ([942bbc1](https://github.com/googleapis/google-cloud-go/commit/942bbc15b99ffd078af4f731a6f249c3b4c48110))

### Bug Fixes

* Fix name collision on SandboxEnvironment.state by renaming enum to SandboxState ([14ea3de](https://github.com/googleapis/google-cloud-go/commit/14ea3de7de6e8e2c769f0d1828705e83097b9ba9))
* Set the agentplatform's dedicated user-agent in header. ([66574db](https://github.com/googleapis/google-cloud-go/commit/66574dbbc932ce9ff36f2e2b58e7f01778dfd88e))

### Documentation

* update README to reflect Gemini Enterprise Agent Platform ([541569e](https://github.com/googleapis/google-cloud-go/commit/541569e80c1154b8742f147fa9667b6794be84eb))

## [0.23.1](https://github.com/googleapis/google-cloud-go/compare/agentplatform/v0.23.0...agentplatform/v0.23.1) (2026-12-12)


### Bug Fixes

* **agentplatform:** Resolve endpoints using GOOGLE_CLOUD_UNIVERSE_DOMAIN ([#21061](https://github.com/googleapis/google-cloud-go/issues/21061)) ([8ac3d27](https://github.com/googleapis/google-cloud-go/commit/8ac3d2768689a4e4544a8534a888a08932cded03))

## [0.23.0](https://github.com/googleapis/google-cloud-go/compare/agentplatform/v0.22.1...agentplatform/v0.23.0) (2026-11-05)


### Features

* Add client.memory_banks.update method. ([#20778](https://github.com/googleapis/google-cloud-go/issues/20778)) ([4fb1674](https://github.com/googleapis/google-cloud-go/commit/4fb167459cd5db411b87233b27e4b1f255fe55da))

## [0.22.1](https://github.com/googleapis/google-cloud-go/compare/agentplatform/v0.22.0...agentplatform/v0.22.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [0.22.0](https://github.com/googleapis/google-cloud-go/compare/agentplatform/v0.21.0...agentplatform/v0.22.0) (2026-09-23)


### Features

* Add new fields ([bcbcd0f](https://github.com/googleapis/google-cloud-go/commit/bcbcd0f855f076f7ef962910603c71efc7b4a83b))
* Add revision_labels, revision_expire_time, revision_ttl, disable_memory_revisions, metadata, metadata_merge_strategy and overlap_event_count to Memory Bank IngestEvents API ([6f4e42b](https://github.com/googleapis/google-cloud-go/commit/6f4e42b8f8f28c602c81f424c824c8e328485fed))
* Add sandbox templates and snapshots submodules to the Vertex AI GenAI SDK for Go. ([83faf92](https://github.com/googleapis/google-cloud-go/commit/83faf9207d560962f9aacf350f1293f91b053733))
* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))
* Expose service_attachment field on SandboxEnvironmentConnectionInfo across Python, Java, JS, and Go SDKs. ([165cd73](https://github.com/googleapis/google-cloud-go/commit/165cd73c5eff6af4fb61d3196264199eccd2025d))
* Onboard Vertex Model Garden to GenAI Python SDK: Add list_custom_model_deploy_options support ([1eb96d0](https://github.com/googleapis/google-cloud-go/commit/1eb96d0915c3ffbc040b48325e523e1a9f0dc337))
* Onboard Vertex Model Garden to GenAI Python SDK: Add list_publisher_model_deploy_options support ([24a976e](https://github.com/googleapis/google-cloud-go/commit/24a976e8805e716c8d01ffe9dd7045aefdb8ee69))

## [0.20.0](https://github.com/googleapis/google-cloud-go/releases/tag/agentplatform%2Fv0.20.0) (2026-05-07)

### Features

* Add structured data and memory type to Memory. ([32a256f](https://github.com/googleapis/google-cloud-go/commit/32a256f9daba9dbf640fd5d0f9a8975b0e35c72d))
* Agent Platform for go ([2b08b5d](https://github.com/googleapis/google-cloud-go/commit/2b08b5d36be63ce10990efbdc4ab694cfc2a3686))
