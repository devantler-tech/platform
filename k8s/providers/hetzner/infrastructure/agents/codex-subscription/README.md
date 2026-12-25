# Retained Codex canary storage

The standalone Codex canary proved ChatGPT sign-in and token refresh before the
[OpenAI subscription lane](../openai-subscription/) moved into kagent. Its original
[canary receipt](https://github.com/devantler-tech/monorepo/issues/4941#issuecomment-7351797613)
remains available.

Flux still declares the protected namespace and the current canary sign-in
claim. The earlier claim also remains protected in production. Follow
[the persistence retirement procedure](../../../../../../docs/production-lane.md)
when retiring either claim.
