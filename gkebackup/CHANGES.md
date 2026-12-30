# Changes



## [1.17.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.16.1...gkebackup/v1.17.0) (2026-12-16)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [1.16.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.16.0...gkebackup/v1.16.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [1.16.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.15.0...gkebackup/v1.16.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [1.15.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.14.0...gkebackup/v1.15.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [1.14.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.13.0...gkebackup/v1.14.0) (2026-07-13)


### Features

* **o11y:** Regenerate clients for LRO tracing ([#20107](https://github.com/googleapis/google-cloud-go/issues/20107)) ([779074e](https://github.com/googleapis/google-cloud-go/commit/779074edd267a26520bae459307660953129eb07))

## [1.13.0](https://github.com/googleapis/google-cloud-go/releases/tag/gkebackup%2Fv1.13.0) (2026-05-07)

## [1.12.0](https://github.com/googleapis/google-cloud-go/releases/tag/gkebackup%2Fv1.12.0) (2026-04-30)

## [1.11.0](https://github.com/googleapis/google-cloud-go/releases/tag/gkebackup%2Fv1.11.0) (2026-04-13)

## [1.10.0](https://github.com/googleapis/google-cloud-go/releases/tag/gkebackup%2Fv1.10.0) (2026-04-09)

## [1.9.0](https://github.com/googleapis/google-cloud-go/releases/tag/gkebackup%2Fv1.9.0) (2026-04-02)

## [1.8.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.8.0...gkebackup/v1.8.1) (2025-09-18)


### Bug Fixes

* **gkebackup:** Upgrade gRPC service registration func ([a10ecc9](https://github.com/googleapis/google-cloud-go/commit/a10ecc9b3c22e320e9a32dedef7248b42465cd49))

## [1.8.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.7.0...gkebackup/v1.8.0) (2025-05-21)


### Features

* **gkebackup:** Add BackupChannel field in BackupPlan ([2aaada3](https://github.com/googleapis/google-cloud-go/commit/2aaada3fb7a9d3eaacec3351019e225c4038646b))
* **gkebackup:** Add BackupConfig of Backups in BackupPlanBinding ([2aaada3](https://github.com/googleapis/google-cloud-go/commit/2aaada3fb7a9d3eaacec3351019e225c4038646b))
* **gkebackup:** Add RestoreChannel field in RestorePlan ([2aaada3](https://github.com/googleapis/google-cloud-go/commit/2aaada3fb7a9d3eaacec3351019e225c4038646b))
* **gkebackup:** Add support for Project ID in BackupChannel and RestoreChannel ([2aaada3](https://github.com/googleapis/google-cloud-go/commit/2aaada3fb7a9d3eaacec3351019e225c4038646b))


### Documentation

* **gkebackup:** Minor documentation fixes ([2aaada3](https://github.com/googleapis/google-cloud-go/commit/2aaada3fb7a9d3eaacec3351019e225c4038646b))

## [1.7.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.5...gkebackup/v1.7.0) (2025-04-30)


### Features

* **gkebackup:** Adding `CLEANED_UP` enum in state field of volume.proto ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **gkebackup:** Adding `last_successful_backup_time` field in BackupPlan ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **gkebackup:** Adding `VALIDATING` enum in state field of restore.proto ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **gkebackup:** Adding new BackupChannel, RestoreChannel, BackupPlanBinding and RestorePlanBinding ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **gkebackup:** Generation of new cross project APIs ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))


### Documentation

* **gkebackup:** Minor documentation fixes ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))

## [1.6.5](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.4...gkebackup/v1.6.5) (2025-04-15)


### Bug Fixes

* **gkebackup:** Update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))

## [1.6.4](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.3...gkebackup/v1.6.4) (2025-03-13)


### Bug Fixes

* **gkebackup:** Update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))

## [1.6.3](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.2...gkebackup/v1.6.3) (2025-01-02)


### Bug Fixes

* **gkebackup:** Update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))

## [1.6.2](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.1...gkebackup/v1.6.2) (2024-10-23)


### Bug Fixes

* **gkebackup:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **gkebackup:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))

## [1.6.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.6.0...gkebackup/v1.6.1) (2024-09-12)


### Bug Fixes

* **gkebackup:** Bump dependencies ([2ddeb15](https://github.com/googleapis/google-cloud-go/commit/2ddeb1544a53188a7592046b98913982f1b0cf04))

## [1.6.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.5...gkebackup/v1.6.0) (2024-08-20)


### Features

* **gkebackup:** Add support for Go 1.23 iterators ([84461c0](https://github.com/googleapis/google-cloud-go/commit/84461c0ba464ec2f951987ba60030e37c8a8fc18))

## [1.5.5](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.4...gkebackup/v1.5.5) (2024-08-08)


### Bug Fixes

* **gkebackup:** Update google.golang.org/api to v0.191.0 ([5b32644](https://github.com/googleapis/google-cloud-go/commit/5b32644eb82eb6bd6021f80b4fad471c60fb9d73))

## [1.5.4](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.3...gkebackup/v1.5.4) (2024-07-24)


### Bug Fixes

* **gkebackup:** Update dependencies ([257c40b](https://github.com/googleapis/google-cloud-go/commit/257c40bd6d7e59730017cf32bda8823d7a232758))

## [1.5.3](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.2...gkebackup/v1.5.3) (2024-07-10)


### Bug Fixes

* **gkebackup:** Bump google.golang.org/grpc@v1.64.1 ([8ecc4e9](https://github.com/googleapis/google-cloud-go/commit/8ecc4e9622e5bbe9b90384d5848ab816027226c5))

## [1.5.2](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.1...gkebackup/v1.5.2) (2024-07-01)


### Bug Fixes

* **gkebackup:** Bump google.golang.org/api@v0.187.0 ([8fa9e39](https://github.com/googleapis/google-cloud-go/commit/8fa9e398e512fd8533fd49060371e61b5725a85b))

## [1.5.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.5.0...gkebackup/v1.5.1) (2024-06-26)


### Bug Fixes

* **gkebackup:** Enable new auth lib ([b95805f](https://github.com/googleapis/google-cloud-go/commit/b95805f4c87d3e8d10ea23bd7a2d68d7a4157568))

## [1.5.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.4.1...gkebackup/v1.5.0) (2024-05-22)


### Features

* **gkebackup:** Add fine-grained restore ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))
* **gkebackup:** Add gitops ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))
* **gkebackup:** Add restore order ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))
* **gkebackup:** Add strict-permissive mode ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))
* **gkebackup:** Add volume restore flexibility ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))


### Documentation

* **gkebackup:** Update duration comment to include new validation from smart scheduling ([a07781a](https://github.com/googleapis/google-cloud-go/commit/a07781a7a28a9895f776742b3bdf1be963ce95e9))

## [1.4.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.4.0...gkebackup/v1.4.1) (2024-05-01)


### Bug Fixes

* **gkebackup:** Bump x/net to v0.24.0 ([ba31ed5](https://github.com/googleapis/google-cloud-go/commit/ba31ed5fda2c9664f2e1cf972469295e63deb5b4))

## [1.4.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.6...gkebackup/v1.4.0) (2024-03-27)


### Features

* **gkebackup:** Add smart scheduling ([#9644](https://github.com/googleapis/google-cloud-go/issues/9644)) ([f8ff971](https://github.com/googleapis/google-cloud-go/commit/f8ff971366999aefb5eb5189c6c9e2bd76a05d9e))

## [1.3.6](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.5...gkebackup/v1.3.6) (2024-03-14)


### Bug Fixes

* **gkebackup:** Update protobuf dep to v1.33.0 ([30b038d](https://github.com/googleapis/google-cloud-go/commit/30b038d8cac0b8cd5dd4761c87f3f298760dd33a))

## [1.3.5](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.4...gkebackup/v1.3.5) (2024-01-30)


### Bug Fixes

* **gkebackup:** Enable universe domain resolution options ([fd1d569](https://github.com/googleapis/google-cloud-go/commit/fd1d56930fa8a747be35a224611f4797b8aeb698))

## [1.3.4](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.3...gkebackup/v1.3.4) (2023-11-01)


### Bug Fixes

* **gkebackup:** Bump google.golang.org/api to v0.149.0 ([8d2ab9f](https://github.com/googleapis/google-cloud-go/commit/8d2ab9f320a86c1c0fab90513fc05861561d0880))

## [1.3.3](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.2...gkebackup/v1.3.3) (2023-10-26)


### Bug Fixes

* **gkebackup:** Update grpc-go to v1.59.0 ([81a97b0](https://github.com/googleapis/google-cloud-go/commit/81a97b06cb28b25432e4ece595c55a9857e960b7))

## [1.3.2](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.1...gkebackup/v1.3.2) (2023-10-12)


### Bug Fixes

* **gkebackup:** Update golang.org/x/net to v0.17.0 ([174da47](https://github.com/googleapis/google-cloud-go/commit/174da47254fefb12921bbfc65b7829a453af6f5d))

## [1.3.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.3.0...gkebackup/v1.3.1) (2023-08-08)


### Documentation

* **gkebackup:** Minor formatting ([b4349cc](https://github.com/googleapis/google-cloud-go/commit/b4349cc507870ff8629bbc07de578b63bb889626))

## [1.3.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.2.1...gkebackup/v1.3.0) (2023-06-27)


### Features

* **gkebackup:** Added new restore scope options ([#8176](https://github.com/googleapis/google-cloud-go/issues/8176)) ([1da334c](https://github.com/googleapis/google-cloud-go/commit/1da334c0cbeed9cfb8df0551714721284d164d60))

## [1.2.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.2.0...gkebackup/v1.2.1) (2023-06-20)


### Bug Fixes

* **gkebackup:** REST query UpdateMask bug ([df52820](https://github.com/googleapis/google-cloud-go/commit/df52820b0e7721954809a8aa8700b93c5662dc9b))

## [1.2.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.1.0...gkebackup/v1.2.0) (2023-06-12)


### Features

* **gkebackup:** Add operation, location, iampolicy mixin methods ([#8083](https://github.com/googleapis/google-cloud-go/issues/8083)) ([fd27617](https://github.com/googleapis/google-cloud-go/commit/fd2761778637cdfcf7be82960119698fd8f9c81e))


### Documentation

* **gkebackup:** Minor documentation fixes ([fa91b47](https://github.com/googleapis/google-cloud-go/commit/fa91b478a55d6347f5c4fd29f2490316b2f31072))

## [1.1.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.0.1...gkebackup/v1.1.0) (2023-05-30)


### Features

* **gkebackup:** Update all direct dependencies ([b340d03](https://github.com/googleapis/google-cloud-go/commit/b340d030f2b52a4ce48846ce63984b28583abde6))

## [1.0.1](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v1.0.0...gkebackup/v1.0.1) (2023-05-08)


### Bug Fixes

* **gkebackup:** Update grpc to v1.55.0 ([1147ce0](https://github.com/googleapis/google-cloud-go/commit/1147ce02a990276ca4f8ab7a1ab65c14da4450ef))

## [1.0.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v0.4.0...gkebackup/v1.0.0) (2023-04-04)


### Features

* **gkebackup:** Promote to GA ([#7643](https://github.com/googleapis/google-cloud-go/issues/7643)) ([60b6610](https://github.com/googleapis/google-cloud-go/commit/60b66105582f142d4cd2d45beeed9b6dbb2ca0ff))

## [0.4.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v0.3.0...gkebackup/v0.4.0) (2023-01-04)


### Features

* **gkebackup:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))

## [0.3.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v0.2.0...gkebackup/v0.3.0) (2022-11-03)


### Features

* **gkebackup:** rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))

## [0.2.0](https://github.com/googleapis/google-cloud-go/compare/gkebackup/v0.1.0...gkebackup/v0.2.0) (2022-10-25)


### Features

* **gkebackup:** start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))

## 0.1.0 (2022-05-16)


### Features

* **gkebackup:** start generating apiv1 ([#6031](https://github.com/googleapis/google-cloud-go/issues/6031)) ([4816e84](https://github.com/googleapis/google-cloud-go/commit/4816e84076d62c0952eec0a7de80a230dc9074fe))
