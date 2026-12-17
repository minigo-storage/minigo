// Object table formatting and authorization only. Excludes React rendering and network time.
global.document = { baseURI: "http://console.test/" };
global.window = { location: { origin: "http://console.test" } };
const { bytes, date, can } = await import("../src/minigo/api.ts");
const session = { permissions: { "arn:aws:s3:::bucket/*": ["s3:*"] } };
const bench = (rows) => {
  const data = Array.from({ length: rows }, (_, i) => ({
    name: "project/files/file-" + i,
    size: 1000 * (i + 1),
    last_modified: "2026-12-14T12:34:56Z",
  }));
  const times = [];
  let guard = 0;
  for (let i = 0; i < 7; i++) {
    const start = performance.now();
    for (const o of data) {
      guard +=
        bytes(o.size).length +
        date(o.last_modified).length +
        Number(can(session, "s3:GetObject", "bucket/" + o.name)) +
        Number(can(session, "s3:DeleteObject", "bucket/" + o.name));
    }
    times.push(+(performance.now() - start).toFixed(2));
  }
  console.log(
    rows,
    "rows, time (ms)",
    times,
    "median after warmup (ms)",
    times.slice(2).sort((a, b) => a - b)[2],
    guard,
  );
};
bench(500);
bench(5000);
