# opensearch-real

Verbatim copies of three files from opensearch-project/OpenSearch at commit
a2399895df5d6d635e5de93ffe2afcac1557c249 (main, fetched 2026-12-15):

- `settings.gradle` from `settings.gradle`
- `plugins/telemetry-otel/build.gradle` from `plugins/telemetry-otel/build.gradle`
- `test/fixtures/hdfs-fixture/build.gradle` from `test/fixtures/hdfs-fixture/build.gradle`

The two build files declare `com.squareup.okhttp3:okhttp` at different
versions: 4.11.0 in telemetry-otel and 5.5.1 in hdfs-fixture. Nothing else
was edited or trimmed.
