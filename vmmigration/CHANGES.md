# Changes


## [1.19.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.18.1...vmmigration/v1.19.0) (2026-12-15)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [1.18.1](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.18.0...vmmigration/v1.18.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [1.18.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.17.0...vmmigration/v1.18.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [1.17.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.16.0...vmmigration/v1.17.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [1.16.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.15.0...vmmigration/v1.16.0) (2026-07-13)


### Features

* **o11y:** Regenerate clients for LRO tracing ([#20107](https://github.com/googleapis/google-cloud-go/issues/20107)) ([779074e](https://github.com/googleapis/google-cloud-go/commit/779074edd267a26520bae459307660953129eb07))

## [1.15.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.15.0) (2026-05-07)

## [1.14.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.14.0) (2026-04-30)

## [1.13.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.13.0) (2026-04-13)

## [1.12.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.12.0) (2026-04-09)

## [1.11.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.11.0) (2026-04-02)

## [1.10.0](https://github.com/googleapis/google-cloud-go/releases/tag/vmmigration%2Fv1.10.0) (2025-12-04)

### Features

* add adaptation modifiers and guest OS features to ImageImport target details ([185951b](https://github.com/googleapis/google-cloud-go/commit/185951b3bea9fb942979e81ce248ccdebb40d94b))
* add adaptation modifiers and storage pools to MigratingVM target defaults ([185951b](https://github.com/googleapis/google-cloud-go/commit/185951b3bea9fb942979e81ce248ccdebb40d94b))

### Documentation

* A comment for message `DataDiskImageImport` is changed ([185951b](https://github.com/googleapis/google-cloud-go/commit/185951b3bea9fb942979e81ce248ccdebb40d94b))
* A comment for method `CancelImageImportJob` in service `VmMigration` is changed ([185951b](https://github.com/googleapis/google-cloud-go/commit/185951b3bea9fb942979e81ce248ccdebb40d94b))

## [1.9.1](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.9.0...vmmigration/v1.9.1) (2025-09-22)


### Bug Fixes

* **vmmigration:** Upgrade gRPC service registration func ([3637617](https://github.com/googleapis/google-cloud-go/commit/36376171b889310bb1e9ce57be208983b210b816))

## [1.9.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.6...vmmigration/v1.9.0) (2025-09-11)


### Features

* **vmmigration:** API for extending the time to live (TTL) of a Migrating VM ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Azure as a source ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** CMEK support ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Cutover forecast ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Image Import ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Machine Image Import ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Migration warnings in addition to errors ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Multiple additional supported target details ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** OS capabilities detection ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** VM disk migration ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))


### Bug Fixes

* **vmmigration:** Changed field behavior for an existing field `key` in message `.google.cloud.vmmigration.v1.AwsSourceDetails` to `required` to protect from incorrect input ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Changed field behavior for an existing field `project` in message `.google.cloud.vmmigration.v1.TargetProject` to `required` to protect from incorrect input ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))
* **vmmigration:** Changed field behavior for an existing field `value` in message `.google.cloud.vmmigration.v1.AwsSourceDetails` to `required` to protect from incorrect input ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))


### Documentation

* **vmmigration:** Updated comments and descriptions to improve clarity ([d73f912](https://github.com/googleapis/google-cloud-go/commit/d73f9123be77bb3278f48d510cd0fb22feb605bc))

## [1.8.6](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.5...vmmigration/v1.8.6) (2025-04-15)


### Bug Fixes

* **vmmigration:** Update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))

## [1.8.5](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.4...vmmigration/v1.8.5) (2025-03-13)


### Bug Fixes

* **vmmigration:** Update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))

## [1.8.4](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.3...vmmigration/v1.8.4) (2025-03-06)


### Bug Fixes

* **vmmigration:** Fix out-of-sync version.go ([28f0030](https://github.com/googleapis/google-cloud-go/commit/28f00304ebb13abfd0da2f45b9b79de093cca1ec))

## [1.8.3](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.2...vmmigration/v1.8.3) (2025-01-02)


### Bug Fixes

* **vmmigration:** Update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))

## [1.8.2](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.1...vmmigration/v1.8.2) (2024-10-23)


### Bug Fixes

* **vmmigration:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **vmmigration:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([2b8ca4b](https://github.com/googleapis/google-cloud-go/commit/2b8ca4b4127ce3025c7a21cc7247510e07cc5625))

## [1.8.1](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.8.0...vmmigration/v1.8.1) (2024-09-12)


### Bug Fixes

* **vmmigration:** Bump dependencies ([2ddeb15](https://github.com/googleapis/google-cloud-go/commit/2ddeb1544a53188a7592046b98913982f1b0cf04))

## [1.8.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.12...vmmigration/v1.8.0) (2024-08-20)


### Features

* **vmmigration:** Add support for Go 1.23 iterators ([84461c0](https://github.com/googleapis/google-cloud-go/commit/84461c0ba464ec2f951987ba60030e37c8a8fc18))

## [1.7.12](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.11...vmmigration/v1.7.12) (2024-08-08)


### Bug Fixes

* **vmmigration:** Update google.golang.org/api to v0.191.0 ([5b32644](https://github.com/googleapis/google-cloud-go/commit/5b32644eb82eb6bd6021f80b4fad471c60fb9d73))

## [1.7.11](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.10...vmmigration/v1.7.11) (2024-07-24)


### Bug Fixes

* **vmmigration:** Update dependencies ([257c40b](https://github.com/googleapis/google-cloud-go/commit/257c40bd6d7e59730017cf32bda8823d7a232758))

## [1.7.10](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.9...vmmigration/v1.7.10) (2024-07-10)


### Bug Fixes

* **vmmigration:** Bump google.golang.org/grpc@v1.64.1 ([8ecc4e9](https://github.com/googleapis/google-cloud-go/commit/8ecc4e9622e5bbe9b90384d5848ab816027226c5))

## [1.7.9](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.8...vmmigration/v1.7.9) (2024-07-01)


### Bug Fixes

* **vmmigration:** Bump google.golang.org/api@v0.187.0 ([8fa9e39](https://github.com/googleapis/google-cloud-go/commit/8fa9e398e512fd8533fd49060371e61b5725a85b))

## [1.7.8](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.7...vmmigration/v1.7.8) (2024-06-26)


### Bug Fixes

* **vmmigration:** Enable new auth lib ([b95805f](https://github.com/googleapis/google-cloud-go/commit/b95805f4c87d3e8d10ea23bd7a2d68d7a4157568))

## [1.7.7](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.6...vmmigration/v1.7.7) (2024-05-01)


### Bug Fixes

* **vmmigration:** Add internaloption.WithDefaultEndpointTemplate ([3b41408](https://github.com/googleapis/google-cloud-go/commit/3b414084450a5764a0248756e95e13383a645f90))
* **vmmigration:** Bump x/net to v0.24.0 ([ba31ed5](https://github.com/googleapis/google-cloud-go/commit/ba31ed5fda2c9664f2e1cf972469295e63deb5b4))

## [1.7.6](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.5...vmmigration/v1.7.6) (2024-03-14)


### Bug Fixes

* **vmmigration:** Update protobuf dep to v1.33.0 ([30b038d](https://github.com/googleapis/google-cloud-go/commit/30b038d8cac0b8cd5dd4761c87f3f298760dd33a))

## [1.7.5](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.4...vmmigration/v1.7.5) (2024-01-30)


### Bug Fixes

* **vmmigration:** Enable universe domain resolution options ([fd1d569](https://github.com/googleapis/google-cloud-go/commit/fd1d56930fa8a747be35a224611f4797b8aeb698))

## [1.7.4](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.3...vmmigration/v1.7.4) (2023-11-01)


### Bug Fixes

* **vmmigration:** Bump google.golang.org/api to v0.149.0 ([8d2ab9f](https://github.com/googleapis/google-cloud-go/commit/8d2ab9f320a86c1c0fab90513fc05861561d0880))

## [1.7.3](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.2...vmmigration/v1.7.3) (2023-10-26)


### Bug Fixes

* **vmmigration:** Update grpc-go to v1.59.0 ([81a97b0](https://github.com/googleapis/google-cloud-go/commit/81a97b06cb28b25432e4ece595c55a9857e960b7))

## [1.7.2](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.1...vmmigration/v1.7.2) (2023-10-12)


### Bug Fixes

* **vmmigration:** Update golang.org/x/net to v0.17.0 ([174da47](https://github.com/googleapis/google-cloud-go/commit/174da47254fefb12921bbfc65b7829a453af6f5d))

## [1.7.1](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.7.0...vmmigration/v1.7.1) (2023-06-20)


### Bug Fixes

* **vmmigration:** REST query UpdateMask bug ([df52820](https://github.com/googleapis/google-cloud-go/commit/df52820b0e7721954809a8aa8700b93c5662dc9b))

## [1.7.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.6.1...vmmigration/v1.7.0) (2023-05-30)


### Features

* **vmmigration:** Update all direct dependencies ([b340d03](https://github.com/googleapis/google-cloud-go/commit/b340d030f2b52a4ce48846ce63984b28583abde6))

## [1.6.1](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.6.0...vmmigration/v1.6.1) (2023-05-08)


### Bug Fixes

* **vmmigration:** Update grpc to v1.55.0 ([1147ce0](https://github.com/googleapis/google-cloud-go/commit/1147ce02a990276ca4f8ab7a1ab65c14da4450ef))

## [1.6.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.5.0...vmmigration/v1.6.0) (2023-03-15)


### Features

* **vmmigration:** Update iam and longrunning deps ([91a1f78](https://github.com/googleapis/google-cloud-go/commit/91a1f784a109da70f63b96414bba8a9b4254cddd))

## [1.5.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.4.0...vmmigration/v1.5.0) (2023-01-18)


### Features

* **vmmigration:** AWS as a source feat: Cycles history feat: Cycle\Clone\Cutover steps ([ee41485](https://github.com/googleapis/google-cloud-go/commit/ee41485860bcbbd09ce4e28ee6ddca81a5f17211))

## [1.4.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.3.0...vmmigration/v1.4.0) (2023-01-04)


### Features

* **vmmigration:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))

## [1.3.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.2.0...vmmigration/v1.3.0) (2022-11-03)


### Features

* **vmmigration:** rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))

## [1.2.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.1.0...vmmigration/v1.2.0) (2022-10-25)


### Features

* **vmmigration:** start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))

## [1.1.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v1.0.0...vmmigration/v1.1.0) (2022-07-19)


### Features

* **vmmigration:** Rename product feat: API updates ([53246aa](https://github.com/googleapis/google-cloud-go/commit/53246aa18cb9c79471ecc84878b5e3f166086404))

## [1.0.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v0.3.0...vmmigration/v1.0.0) (2022-06-29)


### Features

* **vmmigration:** release 1.0.0 ([7678be5](https://github.com/googleapis/google-cloud-go/commit/7678be543d9130dcd8fc4147608a10b70faef44e))


### Miscellaneous Chores

* **vmmigration:** release 1.0.0 ([7951d3e](https://github.com/googleapis/google-cloud-go/commit/7951d3ee06f769e2fe8d4695c494eca0e264d875))

## [0.3.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v0.2.0...vmmigration/v0.3.0) (2022-02-23)


### Features

* **vmmigration:** set versionClient to module version ([55f0d92](https://github.com/googleapis/google-cloud-go/commit/55f0d92bf112f14b024b4ab0076c9875a17423c9))

## [0.2.0](https://github.com/googleapis/google-cloud-go/compare/vmmigration/v0.1.0...vmmigration/v0.2.0) (2022-02-14)


### Features

* **vmmigration:** add file for tracking version ([17b36ea](https://github.com/googleapis/google-cloud-go/commit/17b36ead42a96b1a01105122074e65164357519e))

## v0.1.0

- feat(vmmigration): start generating clients
