# Changes

## [1.31.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.30.1...asset/v1.31.0) (2026-12-15)


### Features

* **all:** Bump gapic-generator-go to v0.67.1 ([#21174](https://github.com/googleapis/google-cloud-go/issues/21174)) ([1d5c1dd](https://github.com/googleapis/google-cloud-go/commit/1d5c1ddf7ddb3443c14500a552f1cd6c83256a97))

## [1.30.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.30.0...asset/v1.30.1) (2026-10-28)


### Bug Fixes

* Adds additional validation for REST RPC requests ([#20753](https://github.com/googleapis/google-cloud-go/issues/20753)) ([7827181](https://github.com/googleapis/google-cloud-go/commit/7827181e7cb653fb69645c538b162b2c7490b0bb))

## [1.30.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.29.0...asset/v1.30.0) (2026-10-22)


### Features

* Update API sources and regenerate ([#20728](https://github.com/googleapis/google-cloud-go/issues/20728)) ([ab1da9d](https://github.com/googleapis/google-cloud-go/commit/ab1da9d200416594ae18fa7a2944961f1c92c928))

## [1.29.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.28.0...asset/v1.29.0) (2026-09-23)


### Features

* **all:** Update supported go versions ([#20520](https://github.com/googleapis/google-cloud-go/issues/20520)) ([90413d3](https://github.com/googleapis/google-cloud-go/commit/90413d3e9d381ef4b92e3c496d98b023c5b2d8cc))

## [1.28.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.27.0...asset/v1.28.0) (2026-07-13)


### Features

* **o11y:** Regenerate clients for LRO tracing ([#20107](https://github.com/googleapis/google-cloud-go/issues/20107)) ([779074e](https://github.com/googleapis/google-cloud-go/commit/779074edd267a26520bae459307660953129eb07))

## [1.27.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.27.0) (2026-05-07)

## [1.26.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.26.0) (2026-04-30)

## [1.25.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.25.0) (2026-04-13)

## [1.24.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.24.0) (2026-04-09)

## [1.23.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.23.0) (2026-04-02)

## [1.22.1](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.22.1) (2026-02-06)


### Features

* **asset:** Enable AllowHardBoundTokens for Go library ([#13346](https://github.com/googleapis/google-cloud-go/pull/13346)) ([29b6c97](https://github.com/googleapis/google-cloud-go/commit/29b6c97d99fb4a139b7cf571ef628297faa47b11))

## [1.22.0](https://github.com/googleapis/google-cloud-go/releases/tag/asset%2Fv1.22.0) (2025-10-10)

### Features

* Upgrade to Go 1.24 (#12781) ([4f1129c](https://github.com/googleapis/google-cloud-go/commit/4f1129c))

## [1.21.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.21.0...asset/v1.21.1) (2025-05-13)


### Documentation

* **asset:** Fix typos in documentation ([#12205](https://github.com/googleapis/google-cloud-go/issues/12205)) ([35b4f4a](https://github.com/googleapis/google-cloud-go/commit/35b4f4aced4a5dc79f1315c74feaac7d11657f8a))

## [1.21.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.6...asset/v1.21.0) (2025-04-30)


### Features

* **asset:** A new field `enrichments` is added to message `.google.cloud.asset.v1.ResourceSearchResult` ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A new message `AssetEnrichment` is added ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A new message `ResourceOwners` is added ([#12029](https://github.com/googleapis/google-cloud-go/issues/12029)) ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A new value `GOVERN_TAGS` is added to enum `MethodType` ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A new value `REMOVE_GRANT` is added to enum `MethodType` ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))


### Documentation

* **asset:** A comment for field `attached_resource` in message `.google.cloud.asset.v1.EffectiveTagDetails` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A comment for field `consolidated_policy` in message `.google.cloud.asset.v1.AnalyzeOrgPoliciesResponse` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A comment for field `policy_bundle` in message `.google.cloud.asset.v1.AnalyzeOrgPoliciesResponse` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A comment for field `policy_bundle` in message `.google.cloud.asset.v1.AnalyzeOrgPolicyGovernedAssetsResponse` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A comment for field `policy_bundle` in message `.google.cloud.asset.v1.AnalyzeOrgPolicyGovernedContainersResponse` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))
* **asset:** A comment for field `service_account_impersonation_analysis` in message `.google.cloud.asset.v1.AnalyzeIamPolicyResponse` is changed ([a95a0bf](https://github.com/googleapis/google-cloud-go/commit/a95a0bf4172b8a227955a0353fd9c845f4502411))

## [1.20.6](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.5...asset/v1.20.6) (2025-04-15)


### Bug Fixes

* **asset:** Update google.golang.org/api to 0.229.0 ([3319672](https://github.com/googleapis/google-cloud-go/commit/3319672f3dba84a7150772ccb5433e02dab7e201))

## [1.20.5](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.4...asset/v1.20.5) (2025-03-13)


### Bug Fixes

* **asset:** Update golang.org/x/net to 0.37.0 ([1144978](https://github.com/googleapis/google-cloud-go/commit/11449782c7fb4896bf8b8b9cde8e7441c84fb2fd))

## [1.20.4](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.3...asset/v1.20.4) (2025-01-02)


### Bug Fixes

* **asset:** Update golang.org/x/net to v0.33.0 ([e9b0b69](https://github.com/googleapis/google-cloud-go/commit/e9b0b69644ea5b276cacff0a707e8a5e87efafc9))

## [1.20.3](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.2...asset/v1.20.3) (2024-10-23)


### Bug Fixes

* **asset:** Update google.golang.org/api to v0.203.0 ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))
* **asset:** WARNING: On approximately Dec 1, 2024, an update to Protobuf will change service registration function signatures to use an interface instead of a concrete type in generated .pb.go files. This change is expected to affect very few if any users of this client library. For more information, see https://togithub.com/googleapis/google-cloud-go/issues/11020. ([8bb87d5](https://github.com/googleapis/google-cloud-go/commit/8bb87d56af1cba736e0fe243979723e747e5e11e))

## [1.20.2](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.1...asset/v1.20.2) (2024-09-19)


### Documentation

* **asset:** Comments are clarified for certain fields in messages `QueryAssetsResponse` and `ResourceSearchResult` ([c56f8ac](https://github.com/googleapis/google-cloud-go/commit/c56f8ac77567ab52f374fdd02364a2c0a3df879c))

## [1.20.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.20.0...asset/v1.20.1) (2024-09-12)


### Bug Fixes

* **asset:** Bump dependencies ([2ddeb15](https://github.com/googleapis/google-cloud-go/commit/2ddeb1544a53188a7592046b98913982f1b0cf04))

## [1.20.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.6...asset/v1.20.0) (2024-08-20)


### Features

* **asset:** Add support for Go 1.23 iterators ([84461c0](https://github.com/googleapis/google-cloud-go/commit/84461c0ba464ec2f951987ba60030e37c8a8fc18))

## [1.19.6](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.5...asset/v1.19.6) (2024-08-08)


### Bug Fixes

* **asset:** Update google.golang.org/api to v0.191.0 ([5b32644](https://github.com/googleapis/google-cloud-go/commit/5b32644eb82eb6bd6021f80b4fad471c60fb9d73))

## [1.19.5](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.4...asset/v1.19.5) (2024-07-24)


### Bug Fixes

* **asset:** Update dependencies ([257c40b](https://github.com/googleapis/google-cloud-go/commit/257c40bd6d7e59730017cf32bda8823d7a232758))

## [1.19.4](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.3...asset/v1.19.4) (2024-07-10)


### Bug Fixes

* **asset:** Bump google.golang.org/grpc@v1.64.1 ([8ecc4e9](https://github.com/googleapis/google-cloud-go/commit/8ecc4e9622e5bbe9b90384d5848ab816027226c5))

## [1.19.3](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.2...asset/v1.19.3) (2024-07-01)


### Bug Fixes

* **asset:** Bump google.golang.org/api@v0.187.0 ([8fa9e39](https://github.com/googleapis/google-cloud-go/commit/8fa9e398e512fd8533fd49060371e61b5725a85b))

## [1.19.2](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.1...asset/v1.19.2) (2024-06-26)


### Bug Fixes

* **asset:** Enable new auth lib ([b95805f](https://github.com/googleapis/google-cloud-go/commit/b95805f4c87d3e8d10ea23bd7a2d68d7a4157568))

## [1.19.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.19.0...asset/v1.19.1) (2024-05-01)


### Bug Fixes

* **asset:** Bump x/net to v0.24.0 ([ba31ed5](https://github.com/googleapis/google-cloud-go/commit/ba31ed5fda2c9664f2e1cf972469295e63deb5b4))

## [1.19.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.18.1...asset/v1.19.0) (2024-04-15)


### Features

* **asset:** Add tag key id support ([fe85be0](https://github.com/googleapis/google-cloud-go/commit/fe85be03d1e6ba69182ff1045a3faed15aa00128))

## [1.18.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.18.0...asset/v1.18.1) (2024-03-14)


### Bug Fixes

* **asset:** Update protobuf dep to v1.33.0 ([30b038d](https://github.com/googleapis/google-cloud-go/commit/30b038d8cac0b8cd5dd4761c87f3f298760dd33a))

## [1.18.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.17.2...asset/v1.18.0) (2024-03-07)


### Features

* **asset:** Add `asset_type` field to `GovernedIamPolicy` and `GovernedResource` ([a74cbbe](https://github.com/googleapis/google-cloud-go/commit/a74cbbee6be0c02e0280f115119596da458aa707))

## [1.17.2](https://github.com/googleapis/google-cloud-go/compare/asset/v1.17.1...asset/v1.17.2) (2024-02-09)


### Documentation

* **asset:** Updated comments ([46a5050](https://github.com/googleapis/google-cloud-go/commit/46a50502f033ff0afe2f17b5f1e9812a956e190e))

## [1.17.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.17.0...asset/v1.17.1) (2024-01-30)


### Bug Fixes

* **asset:** Enable universe domain resolution options ([fd1d569](https://github.com/googleapis/google-cloud-go/commit/fd1d56930fa8a747be35a224611f4797b8aeb698))

## [1.17.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.16.0...asset/v1.17.0) (2024-01-03)


### Features

* **asset:** Added new resource references to fields in AnalyzeMoveRequest ([69c49f2](https://github.com/googleapis/google-cloud-go/commit/69c49f2537af8064e7b18e4845c3b2fbd502f141))

## [1.16.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.15.3...asset/v1.16.0) (2023-12-13)


### Features

* **asset:** Added messages ExportAssetsResponse, BatchGetAssetsHistoryResponse ([3d9f556](https://github.com/googleapis/google-cloud-go/commit/3d9f55678654fe678d44f3f4a08bf26c3830b653))

## [1.15.3](https://github.com/googleapis/google-cloud-go/compare/asset/v1.15.2...asset/v1.15.3) (2023-11-01)


### Bug Fixes

* **asset:** Bump google.golang.org/api to v0.149.0 ([8d2ab9f](https://github.com/googleapis/google-cloud-go/commit/8d2ab9f320a86c1c0fab90513fc05861561d0880))

## [1.15.2](https://github.com/googleapis/google-cloud-go/compare/asset/v1.15.1...asset/v1.15.2) (2023-10-26)


### Bug Fixes

* **asset:** Update grpc-go to v1.59.0 ([81a97b0](https://github.com/googleapis/google-cloud-go/commit/81a97b06cb28b25432e4ece595c55a9857e960b7))

## [1.15.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.15.0...asset/v1.15.1) (2023-10-12)


### Bug Fixes

* **asset:** Update golang.org/x/net to v0.17.0 ([174da47](https://github.com/googleapis/google-cloud-go/commit/174da47254fefb12921bbfc65b7829a453af6f5d))

## [1.15.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.14.1...asset/v1.15.0) (2023-10-04)


### Features

* **asset:** Add support for directly attached and effective tags ([02a899c](https://github.com/googleapis/google-cloud-go/commit/02a899c95eb9660128506cf94525c5a75bedb308))

## [1.14.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.14.0...asset/v1.14.1) (2023-06-20)


### Bug Fixes

* **asset:** REST query UpdateMask bug ([df52820](https://github.com/googleapis/google-cloud-go/commit/df52820b0e7721954809a8aa8700b93c5662dc9b))

## [1.14.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.13.1...asset/v1.14.0) (2023-05-30)


### Features

* **asset:** Update all direct dependencies ([b340d03](https://github.com/googleapis/google-cloud-go/commit/b340d030f2b52a4ce48846ce63984b28583abde6))

## [1.13.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.13.0...asset/v1.13.1) (2023-05-08)


### Bug Fixes

* **asset:** Update grpc to v1.55.0 ([1147ce0](https://github.com/googleapis/google-cloud-go/commit/1147ce02a990276ca4f8ab7a1ab65c14da4450ef))

## [1.13.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.12.0...asset/v1.13.0) (2023-04-04)


### Features

* **asset:** Add client library support for AssetService v1 AnalyzeOrgPolicies API feat: Add client library support for AssetService v1 AnalyzeOrgPolicyGovernedContainers API feat: Add client library support for AssetService v1 AnalyzeOrgPolicyGovernedAssets API ([493fb47](https://github.com/googleapis/google-cloud-go/commit/493fb4776e5976cd7a0a8f3d12f951b251300081))

## [1.12.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.11.1...asset/v1.12.0) (2023-03-15)


### Features

* **asset:** Update iam and longrunning deps ([91a1f78](https://github.com/googleapis/google-cloud-go/commit/91a1f784a109da70f63b96414bba8a9b4254cddd))

## [1.11.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.11.0...asset/v1.11.1) (2023-01-18)


### Documentation

* **asset:** Brand and typo fixes feat: Policy Analyzer for Organization Policy is publicly available ([8b3b76d](https://github.com/googleapis/google-cloud-go/commit/8b3b76d4c896e3f3338ccd357a5b2b7a6155c773))

## [1.11.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.10.1...asset/v1.11.0) (2023-01-04)


### Features

* **asset:** Add REST client ([06a54a1](https://github.com/googleapis/google-cloud-go/commit/06a54a16a5866cce966547c51e203b9e09a25bc0))

## [1.10.1](https://github.com/googleapis/google-cloud-go/compare/asset/v1.10.0...asset/v1.10.1) (2022-12-01)


### Documentation

* **asset:** Small change for documentation ([7231644](https://github.com/googleapis/google-cloud-go/commit/7231644e71f05abc864924a0065b9ea22a489180))
* **asset:** Small change for documentation ([7231644](https://github.com/googleapis/google-cloud-go/commit/7231644e71f05abc864924a0065b9ea22a489180))

## [1.10.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.9.0...asset/v1.10.0) (2022-11-03)


### Features

* **asset:** rewrite signatures in terms of new location ([3c4b2b3](https://github.com/googleapis/google-cloud-go/commit/3c4b2b34565795537aac1661e6af2442437e34ad))

## [1.9.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.8.0...asset/v1.9.0) (2022-10-25)


### Features

* **asset:** start generating stubs dir ([de2d180](https://github.com/googleapis/google-cloud-go/commit/de2d18066dc613b72f6f8db93ca60146dabcfdcc))

## [1.8.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.7.0...asset/v1.8.0) (2022-10-14)


### Features

* **asset:** add a new searchable field kmsKeys fix: deprecate searchable field kmsKey ([de4e16a](https://github.com/googleapis/google-cloud-go/commit/de4e16a498354ea7271f5b396f7cb2bb430052aa))

## [1.7.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.6.0...asset/v1.7.0) (2022-09-28)


### Features

* **asset:** Add client library support for AssetService v1 SavedQuery APIs Committer: jeffreyai@ ([52dddd1](https://github.com/googleapis/google-cloud-go/commit/52dddd1ed89fbe77e1859311c3b993a77a82bfc7))

## [1.6.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.5.0...asset/v1.6.0) (2022-09-08)


### Features

* **asset:** Rewrite signatures in terms of new types for betas ([#6624](https://github.com/googleapis/google-cloud-go/issues/6624)) ([1ad1aba](https://github.com/googleapis/google-cloud-go/commit/1ad1aba985d58e45774c27aa07cab446c6055ab0))

## [1.5.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.4.0...asset/v1.5.0) (2022-09-06)


### Features

* **asset:** start generating stubs dirs for betas ([#6617](https://github.com/googleapis/google-cloud-go/issues/6617)) ([bb4a220](https://github.com/googleapis/google-cloud-go/commit/bb4a2205c65e9d030abbb73ebec040e0a13fa731))

## [1.4.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.3.0...asset/v1.4.0) (2022-08-18)


### Features

* **asset:** Add client library support for AssetService v1 BatchGetEffectiveIamPolicies API Committer: haochunzhang@ ([370e23e](https://github.com/googleapis/google-cloud-go/commit/370e23eaa342a7055a8d8b6f8fe9420f83afe43e))
* **asset:** Release of query system Committer: lvv@ ([370e23e](https://github.com/googleapis/google-cloud-go/commit/370e23eaa342a7055a8d8b6f8fe9420f83afe43e))

## [1.3.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.2.0...asset/v1.3.0) (2022-06-29)


### Features

* **asset:** start generating REST client for beta clients ([25b7775](https://github.com/googleapis/google-cloud-go/commit/25b77757c1e6f372e03bf99ab7461264bba48d26))

## [1.2.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.1.0...asset/v1.2.0) (2022-02-23)


### Features

* **asset:** set versionClient to module version ([55f0d92](https://github.com/googleapis/google-cloud-go/commit/55f0d92bf112f14b024b4ab0076c9875a17423c9))

## [1.1.0](https://github.com/googleapis/google-cloud-go/compare/asset/v1.0.2...asset/v1.1.0) (2022-02-14)


### Features

* **asset:** add file for tracking version ([17b36ea](https://github.com/googleapis/google-cloud-go/commit/17b36ead42a96b1a01105122074e65164357519e))

### [1.0.2](https://www.github.com/googleapis/google-cloud-go/compare/asset/v1.0.1...asset/v1.0.2) (2022-01-14)


### Bug Fixes

* **asset:** add service_yaml to php_gapic_library targets ([3bbe8c0](https://www.github.com/googleapis/google-cloud-go/commit/3bbe8c0c558c06ef5865bb79eb228b6da667ddb3))

### [1.0.1](https://www.github.com/googleapis/google-cloud-go/compare/asset/v1.0.0...asset/v1.0.1) (2021-09-24)


### Bug Fixes

* **asset:** depend on the existing access_context_manager and os_config clients rather than copying their classes into the asset client ([bddab08](https://www.github.com/googleapis/google-cloud-go/commit/bddab08dfd0b9a0a79b113a46a0dd84dba1f3d3b))

## 1.0.0

Stabilize GA surface.

## [0.2.0](https://www.github.com/googleapis/google-cloud-go/compare/asset/v0.1.0...asset/v0.2.0) (2021-09-09)


### Features

* **asset:** Release of relationships in v1, Add content type Relationship to support relationship export Committer: lvv@ ([d4c3340](https://www.github.com/googleapis/google-cloud-go/commit/d4c3340bfc8b6793d6d2c8a3ed8ccdb472e1efd3))
* **asset:** Release of relationships in v1, Add content type Relationship to support relationship search Committer: yuwangyw@ ([d9ce9d0](https://www.github.com/googleapis/google-cloud-go/commit/d9ce9d0ee64f59c4e07ce4752bfd721051a95ac7))

## v0.1.0

This is the first tag to carve out asset as its own module. See
[Add a module to a multi-module repository](https://github.com/golang/go/wiki/Modules#is-it-possible-to-add-a-module-to-a-multi-module-repository).
