# Changes

## [1.10.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.9.0...oracledatabase/v1.10.0) (2026-12-15)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [1.9.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.8.0...oracledatabase/v1.9.0) (2026-12-03)


### Features

* Update API sources and regenerate ([#21069](https://github.com/googleapis/google-cloud-go/issues/21069)) ([fa8f493](https://github.com/googleapis/google-cloud-go/commit/fa8f4939cab028493cc37c49b24c49044a6439eb))

## [1.8.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.7.1...oracledatabase/v1.8.0) (2026-10-29)


### Features

* Update API sources and regenerate ([#20773](https://github.com/googleapis/google-cloud-go/issues/20773)) ([f5f113a](https://github.com/googleapis/google-cloud-go/commit/f5f113a0432b80df2608417c8a496198f5a0c026))

## [1.7.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.7.0...oracledatabase/v1.7.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [1.7.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.6.0...oracledatabase/v1.7.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [1.6.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.5.0...oracledatabase/v1.6.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [1.5.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.4.0...oracledatabase/v1.5.0) (2026-08-13)


### Features

* Update API sources and regenerate ([#20369](https://github.com/googleapis/google-cloud-go/issues/20369)) ([bfe3aaf](https://github.com/googleapis/google-cloud-go/commit/bfe3aafc49e0c13815aa0401b1eba47aef4511df))

## [1.4.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.3.0...oracledatabase/v1.4.0) (2026-07-13)


### Features

* **o11y:** Regenerate clients for LRO tracing ([#20107](https://github.com/googleapis/google-cloud-go/issues/20107)) ([779074e](https://github.com/googleapis/google-cloud-go/commit/779074edd267a26520bae459307660953129eb07))

## [1.3.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.2.0...oracledatabase/v1.3.0) (2026-06-26)


### Features

* Update API sources and regenerate ([#20047](https://github.com/googleapis/google-cloud-go/issues/20047)) ([e10c9bf](https://github.com/googleapis/google-cloud-go/commit/e10c9bf14d4fc23906d0b369e106420d44915660))

## [1.2.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v1.1.0...oracledatabase/v1.2.0) (2026-06-22)


### Features

* Update API sources and regenerate ([#20007](https://github.com/googleapis/google-cloud-go/issues/20007)) ([4d633c8](https://github.com/googleapis/google-cloud-go/commit/4d633c893dd35be48ca353da133e7d483151cd3e))

## [1.1.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv1.1.0) (2026-06-11)

### Features

* update API sources and regenerate (#19950) ([c7607be](https://github.com/googleapis/google-cloud-go/commit/c7607be52757b803df345670b5d0621c2bb9ba30))

## [1.0.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv1.0.0) (2026-05-08)

## [0.11.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.11.0) (2026-05-07)

## [0.10.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.10.0) (2026-04-30)

## [0.9.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.9.0) (2026-04-13)

## [0.8.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.8.0) (2026-04-09)

## [0.7.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.7.0) (2026-04-02)

## [0.6.0](https://github.com/googleapis/google-cloud-go/releases/tag/oracledatabase%2Fv0.6.0) (2025-10-22)

### Features

* Expand Oracle Database v1 API to add support for Exadata Exascale (`ExadbVmCluster`, `ExascaleDbStorageVault`), Base Database (`DbSystem`, `Database`, `PluggableDatabase`), and Networking (`OdbNetwork`, `OdbSubnet`). Adds enhancements for Autonomous Database, including Update, Switchover, and Failover operations, CMEK support, and improved disaster recovery fields. Also includes new helper resources for versions and configurations 

### Bug Fixes

* upgrade gRPC service registration func An update to Go gRPC Protobuf generation will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go service files. This change should affect very few client library users. See release notes advisories in https://togithub.com/googleapis/google-cloud-go/pull/11025. 

## [0.5.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.5.0...oracledatabase/v0.5.1) (2025-09-18)


### Bug Fixes

* **oracledatabase:** Upgrade gRPC service registration func ([a10ecc9](https://github.com/googleapis/google-cloud-go/commit/a10ecc9b3c22e320e9a32dedef7248b42465cd49))

## [0.5.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.4.1...oracledatabase/v0.5.0) (2025-04-30)


### Features

* **oracledatabase:** Re-enable gRPC support ([#12075](https://github.com/googleapis/google-cloud-go/issues/12075)) ([19c60f9](https://github.com/googleapis/google-cloud-go/commit/19c60f9ac0489ad408b4a8672c5bf091022eda15))

## [0.4.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.4.0...oracledatabase/v0.4.1) (2025-04-15)


### Bug Fixes

* **oracledatabase:** Update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))

## [0.4.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.3.1...oracledatabase/v0.4.0) (2025-04-15)


### Features

* **oracledatabase:** Add new AutonomousDatabase RPCs ([8d466c4](https://github.com/googleapis/google-cloud-go/commit/8d466c492fb1a15e1e857268397e795287fb844e))

## [0.3.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.3.0...oracledatabase/v0.3.1) (2025-03-25)


### Documentation

* **oracledatabase:** The network and cidr fields of AutonomousDatabase are now marked optional ([427f448](https://github.com/googleapis/google-cloud-go/commit/427f448d9a1a32a2a55a695e9e3a915fcc71ae19))

## [0.3.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.2.1...oracledatabase/v0.3.0) (2025-03-19)


### Features

* **oracledatabase:** Add enum value `State ([671eed9](https://github.com/googleapis/google-cloud-go/commit/671eed979bfdbf199c4c3787d4f18bca1d5883f4))


### Documentation

* **oracledatabase:** Update comment for field `MaintenanceWindow.patching_mode` ([671eed9](https://github.com/googleapis/google-cloud-go/commit/671eed979bfdbf199c4c3787d4f18bca1d5883f4))

## [0.2.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.2.0...oracledatabase/v0.2.1) (2025-03-13)


### Bug Fixes

* **oracledatabase:** Update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))

## [0.2.0](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.1.3...oracledatabase/v0.2.0) (2025-01-08)


### Features

* **oracledatabase:** A new value `ACCOUNT_SUSPENDED` is added to enum `State` ([#11404](https://github.com/googleapis/google-cloud-go/issues/11404)) ([893d27a](https://github.com/googleapis/google-cloud-go/commit/893d27a0b6eb65652ceae79e6ac4497797b52e75))

## [0.1.3](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.1.2...oracledatabase/v0.1.3) (2025-01-02)


### Bug Fixes

* **oracledatabase:** Update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))

## [0.1.2](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.1.1...oracledatabase/v0.1.2) (2024-12-11)


### Documentation

* **oracledatabase:** A comment for field `cpu_count` in message `.google.cloud.oracledatabase.v1.CloudExadataInfrastructureProperties` is changed ([d448fbb](https://github.com/googleapis/google-cloud-go/commit/d448fbb8ff228b1081ebbc98ee13e2a49e2b373c))
* **oracledatabase:** A comment for field `db_node_storage_size_gb` in message `.google.cloud.oracledatabase.v1.CloudExadataInfrastructureProperties` is changed ([d448fbb](https://github.com/googleapis/google-cloud-go/commit/d448fbb8ff228b1081ebbc98ee13e2a49e2b373c))
* **oracledatabase:** A comment for field `memory_size_gb` in message `.google.cloud.oracledatabase.v1.CloudExadataInfrastructureProperties` is changed ([d448fbb](https://github.com/googleapis/google-cloud-go/commit/d448fbb8ff228b1081ebbc98ee13e2a49e2b373c))

## [0.1.1](https://github.com/googleapis/google-cloud-go/compare/oracledatabase/v0.1.0...oracledatabase/v0.1.1) (2024-10-23)


### Bug Fixes

* **oracledatabase:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **oracledatabase:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))

## 0.1.0 (2024-10-09)


### Features

* **oracledatabase:** New clients ([#10975](https://github.com/googleapis/google-cloud-go/issues/10975)) ([5d39a54](https://github.com/googleapis/google-cloud-go/commit/5d39a54f645b118f6de80a14f942595e2c4dc6f9))

## Changes
