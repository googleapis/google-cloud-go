# Changes

## [0.12.0](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.11.1...errorreporting/v0.12.0) (2026-12-15)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [0.11.1](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.11.0...errorreporting/v0.11.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [0.11.0](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.10.0...errorreporting/v0.11.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [0.10.0](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.9.0...errorreporting/v0.10.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [0.9.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.9.0) (2026-05-07)

## [0.8.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.8.0) (2026-04-30)

## [0.7.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.7.0) (2026-04-13)

## [0.6.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.6.0) (2026-04-09)

## [0.5.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.5.0) (2026-04-02)

## [0.4.0](https://github.com/googleapis/google-cloud-go/releases/tag/errorreporting%2Fv0.4.0) (2026-01-08)

### Bug Fixes

* update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))
* update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))
* update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))
* upgrade gRPC service registration func An update to Go gRPC Protobuf generation will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go service files. This change should affect very few client library users. See release notes advisories in https://github.com/googleapis/google-cloud-go/pull/11025. ([a33d766](https://github.com/googleapis/google-cloud-go/commit/a33d766617dd6977a1179d58d9168177af4e1821))

### Documentation

* Removes references as a &#34;global-only&#34; service ([a33d766](https://github.com/googleapis/google-cloud-go/commit/a33d766617dd6977a1179d58d9168177af4e1821))
* Updates documentation with regional resource names for multiple requests ([a33d766](https://github.com/googleapis/google-cloud-go/commit/a33d766617dd6977a1179d58d9168177af4e1821))
* automated code change ([a33d766](https://github.com/googleapis/google-cloud-go/commit/a33d766617dd6977a1179d58d9168177af4e1821))

## [0.3.2](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.3.1...errorreporting/v0.3.2) (2024-12-10)


### Bug Fixes

* **errorreporting:** Bump dependencies ([2ddeb15](https://github.com/googleapis/google-cloud-go/commit/2ddeb1544a53188a7592046b98913982f1b0cf04))
* **errorreporting:** Bump google.golang.org/api@v0.187.0 ([8fa9e39](https://github.com/googleapis/google-cloud-go/commit/8fa9e398e512fd8533fd49060371e61b5725a85b))
* **errorreporting:** Bump google.golang.org/grpc@v1.64.1 ([8ecc4e9](https://github.com/googleapis/google-cloud-go/commit/8ecc4e9622e5bbe9b90384d5848ab816027226c5))
* **errorreporting:** Update dependencies ([257c40b](https://github.com/googleapis/google-cloud-go/commit/257c40bd6d7e59730017cf32bda8823d7a232758))
* **errorreporting:** Update google.golang.org/api to v0.191.0 ([5b32644](https://github.com/googleapis/google-cloud-go/commit/5b32644eb82eb6bd6021f80b4fad471c60fb9d73))
* **errorreporting:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **errorreporting:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))

## [0.3.1](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.3.0...errorreporting/v0.3.1) (2024-07-01)


### Bug Fixes

* **errorreporting:** Add internaloption.WithDefaultEndpointTemplate ([3b41408](https://github.com/googleapis/google-cloud-go/commit/3b414084450a5764a0248756e95e13383a645f90))
* **errorreporting:** Bump x/net to v0.24.0 ([ba31ed5](https://github.com/googleapis/google-cloud-go/commit/ba31ed5fda2c9664f2e1cf972469295e63deb5b4))
* **errorreporting:** Update protobuf dep to v1.33.0 ([30b038d](https://github.com/googleapis/google-cloud-go/commit/30b038d8cac0b8cd5dd4761c87f3f298760dd33a))

## [0.3.0](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.2.0...errorreporting/v0.3.0) (2022-11-17)


### Features

* **errorreporting:** start generating proto stubs ([0eb700d](https://github.com/googleapis/google-cloud-go/commit/0eb700d17c4cac56f59038f0f3ae5a65257a3d38))
* **errorreporting:** start generating REST client for beta clients ([25b7775](https://github.com/googleapis/google-cloud-go/commit/25b77757c1e6f372e03bf99ab7461264bba48d26))

## [0.2.0](https://github.com/googleapis/google-cloud-go/compare/errorreporting/v0.1.0...errorreporting/v0.2.0) (2022-02-14)


### Features

* **errorreporting:** add better version metadata to calls ([d1ad921](https://github.com/googleapis/google-cloud-go/commit/d1ad921d0322e7ce728ca9d255a3cf0437d26add))

## v0.1.0

This is the first tag to carve out errorreporting as its own module. See
[Add a module to a multi-module repository](https://github.com/golang/go/wiki/Modules#is-it-possible-to-add-a-module-to-a-multi-module-repository).
