// Unit tests for CSS external URL filtering in message-renderer.js.
// Runs with Node (`node scripts/test-message-renderer.mjs`) using the real
// vendored showdown and css-tools libraries.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const require = createRequire(import.meta.url);
const staticRoot = path.resolve(import.meta.dirname, '..', 'internal/webui/static');

globalThis.showdown = require(path.join(staticRoot, 'vendor', 'showdown.min.js'));
globalThis.cssTools = require(path.join(staticRoot, 'vendor', 'css-tools.umd.js'));
globalThis.DOMPurify = {
  addHook() {},
  sanitize(html) {
    return html;
  },
};

const { formatSTMessage } = await import(pathToFileURL(path.join(staticRoot, 'message-renderer.js')).href);

let passed = 0;
function test(name, fn) {
  fn();
  passed += 1;
  console.log(`ok - ${name}`);
}

test('strips protocol-relative url(//...)', () => {
  const out = formatSTMessage('<style>.a { color: red; background-image: url(//127.0.0.1:4329/proto-rel.png); }</style>');
  assert.doesNotMatch(out, /proto-rel\.png/i);
  assert.doesNotMatch(out, /background-image/i);
  assert.match(out, /color:\s*red/);
});

test('strips hex-escaped url(http\\3a //...) and 6-digit hex escapes', () => {
  const out1 = formatSTMessage('<style>.b { background-image: url(http\\3a //127.0.0.1:4329/hex-escape.png); color: blue; }</style>');
  assert.doesNotMatch(out1, /hex-escape\.png/i);
  assert.doesNotMatch(out1, /background-image/i);
  assert.match(out1, /color:\s*blue/);

  const out2 = formatSTMessage('<style>.b2 { background-image: url(http\\00003a\\2f\\2f 127.0.0.1:4329/hex6.png); }</style>');
  assert.doesNotMatch(out2, /hex6\.png/i);
  assert.doesNotMatch(out2, /background-image/i);
});

test('strips backslash-escaped url function names (u\\72 l and single-char escapes)', () => {
  const out1 = formatSTMessage('<style>.c1 { background-image: u\\72 l(https://evil.example/a.png); }</style>');
  assert.doesNotMatch(out1, /evil\.example/i);
  assert.doesNotMatch(out1, /background-image/i);

  const out2 = formatSTMessage('<style>.c2 { background-image: u\\r\\l(/relative/secret.png); }</style>');
  assert.doesNotMatch(out2, /secret\.png/i);
  assert.doesNotMatch(out2, /background-image/i);

  const out3 = formatSTMessage('<style>.c3 { background-image: u/*comment*/rl(//evil.example/c.png); }</style>');
  assert.doesNotMatch(out3, /evil\.example/i);
  assert.doesNotMatch(out3, /background-image/i);
});

test('strips external URLs inside @keyframes and vendor-prefixed @-webkit-keyframes', () => {
  const out = formatSTMessage(
    '<style>' +
    '@keyframes kf { from { background-image: url(http://127.0.0.1:4329/kf.png); opacity: 0; } to { background-image: url(//127.0.0.1:4329/kf2.png); opacity: 1; } }' +
    '@-webkit-keyframes wkf { 0% { background-image: url(http\\3a //127.0.0.1:4329/wkf.png); transform: scale(1); } }' +
    '</style>',
  );
  assert.doesNotMatch(out, /kf\.png/i);
  assert.doesNotMatch(out, /kf2\.png/i);
  assert.doesNotMatch(out, /wkf\.png/i);
  assert.doesNotMatch(out, /background-image/i);
  assert.match(out, /opacity:\s*0/);
  assert.match(out, /opacity:\s*1/);
  assert.match(out, /transform:\s*scale\(1\)/);
});

test('strips external URLs inside nested @media > @keyframes', () => {
  const out = formatSTMessage(
    '<style>@media screen { @keyframes nested { from { background-image: url(//127.0.0.1:4329/nested.png); opacity: 0.5; } } }</style>',
  );
  assert.doesNotMatch(out, /nested\.png/i);
  assert.doesNotMatch(out, /background-image/i);
  assert.match(out, /opacity:\s*0\.5/);
});

test('strips @font-face src: url(...) while keeping safe local() fonts', () => {
  const out = formatSTMessage(
    '<style>' +
    '@font-face { font-family: "Evil"; src: url("https://evil.example/font.woff2"); }' +
    '@font-face { font-family: "Safe"; src: local("Arial"); }' +
    '</style>',
  );
  assert.doesNotMatch(out, /evil\.example/i);
  assert.doesNotMatch(out, /font\.woff2/i);
  assert.match(out, /src:\s*local\("Arial"\)/);
});

test('drops @import and @namespace at-rules', () => {
  const out = formatSTMessage(
    '<style>' +
    '@import url("https://evil.example/a.css");' +
    '@import "//evil.example/b.css";' +
    '@namespace svg url(http://www.w3.org/2000/svg);' +
    '.ok { color: green; }' +
    '</style>',
  );
  assert.doesNotMatch(out, /@import/i);
  assert.doesNotMatch(out, /@namespace/i);
  assert.doesNotMatch(out, /evil\.example/i);
  assert.doesNotMatch(out, /w3\.org/i);
  assert.match(out, /color:\s*green/);
});

test('drops case-insensitive and escaped @import/@namespace misparsed as selectors', () => {
  const out = formatSTMessage(
    '<style>' +
    '@IMPORT url("https://evil.example/upper.css");' +
    '@NAMESPACE svg url("https://evil.example/ns");' +
    '@\\69 mport url("https://evil.example/escaped.css");' +
    '.ok { color: green; }' +
    '</style>',
  );
  assert.doesNotMatch(out, /@import|@namespace/i);
  assert.doesNotMatch(out, /evil\.example/i);
});

test('strips image-set(), -webkit-image-set(), src(), and data: URLs', () => {
  const out = formatSTMessage(
    '<style>' +
    '.is1 { background-image: image-set("https://evil.example/a.png" 1x); }' +
    '.is2 { background-image: -webkit-image-set(url("a.png") 1x, url("b.png") 2x); }' +
    '.is3 { background-image: src("https://evil.example/c.png"); }' +
    '.is4 { background-image: url("data:image/svg+xml,<svg xmlns=http://www.w3.org/2000/svg></svg>"); }' +
    '.is5 { background-image: url(data:image/png;base64,AAAA); }' +
    '.is6 { background-image: url(#ok), url(//evil.example/mixed.png); }' +
    '.keep { display: flex; }' +
    '</style>',
  );
  assert.doesNotMatch(out, /image-set/i);
  assert.doesNotMatch(out, /evil\.example/i);
  assert.doesNotMatch(out, /data:image/i);
  assert.doesNotMatch(out, /background-image/i);
  assert.match(out, /display:\s*flex/);
});

test('preserves safe local fragment url(#id) references and benign styling', () => {
  const out = formatSTMessage(
    '<style>' +
    '.card {' +
    '  color: #e2e8f0;' +
    '  background: linear-gradient(135deg, #1a1a2e, #16213e);' +
    '  border-radius: 10px / 20px;' +
    '  border-color: rgb(255 0 0 / 50%);' +
    '  clip-path: url(#my-clip);' +
    '  filter: url("#glow-filter");' +
    '  mask: url(\'#mask_1\');' +
    '  animation: fadeIn 0.3s ease;' +
    '}' +
    '@keyframes fadeIn { from { opacity: 0; } to { opacity: 1; } }' +
    '</style>',
  );
  assert.match(out, /\.msg-prose \.custom-card/);
  assert.match(out, /color:\s*#e2e8f0/);
  assert.match(out, /linear-gradient\(135deg,\s*#1a1a2e,\s*#16213e\)/);
  assert.match(out, /border-radius:\s*10px \/ 20px/);
  assert.match(out, /rgb\(255 0 0 \/ 50%\)/);
  assert.match(out, /clip-path:\s*url\(#my-clip\)/);
  assert.match(out, /filter:\s*url\("#glow-filter"\)/);
  assert.match(out, /mask:\s*url\('#mask_1'\)/);
  assert.match(out, /@keyframes fadeIn/);
});

test('malformed CSS fails closed without emitting raw <style> text', () => {
  const out = formatSTMessage('<style>.broken { background-image: url(//evil.example/x.png); {{{</style>');
  assert.match(out, /CSS ERROR:/);
  assert.doesNotMatch(out, /<style>/i);
  assert.doesNotMatch(out, /evil\.example/i);
});

test('wraps dialogue quotes in <q> while keeping literal punctuation intact', () => {
  const cases = [
    ['straight', 'She said "hello there" quietly.', '<q>"hello there"</q>'],
    ['curly', '她说：“你好世界”。', '<q>“你好世界”</q>'],
    ['guillemet', 'Il dit «bonjour».', '<q>«bonjour»</q>'],
    ['cjk-corner', '彼は「おはよう」と言った。', '<q>「おはよう」</q>'],
    ['white-corner', '『内側の台詞』', '<q>『内側の台詞』</q>'],
    ['fullwidth', '全角＂测试＂引号', '<q>＂测试＂</q>'],
  ];
  for (const [label, input, expected] of cases) {
    const out = formatSTMessage(input);
    assert.ok(out.includes(expected), `${label}: expected ${expected} in ${out}`);
  }
});

test('does not wrap quotes inside code blocks, inline code, or HTML attributes', () => {
  const out = formatSTMessage(
    'Inline `const s = "no-q";` and <span class="hero" data-say="keep">text</span>.\n\n' +
    '```js\nconst msg = "fenced";\n```\n\n' +
    '~~~txt\n“tilde-fenced”\n~~~',
  );
  assert.doesNotMatch(out, /<q>"no-q"<\/q>/);
  assert.doesNotMatch(out, /<q>"hero"<\/q>/);
  assert.doesNotMatch(out, /<q>"keep"<\/q>/);
  assert.doesNotMatch(out, /<q>"fenced"<\/q>/);
  assert.doesNotMatch(out, /<q>“tilde-fenced”<\/q>/);
  assert.match(out, /class="hero"/);
  assert.match(out, /data-say="keep"/);
});

test('styles.css suppresses UA quote pseudo-elements on .msg-prose q for all themes', () => {
  const css = fs.readFileSync(path.join(staticRoot, 'styles.css'), 'utf8');
  assert.match(css, /\.msg-prose\s+q\s*\{[^}]*quotes:\s*none\s*;/);
  assert.match(
    css,
    /\.msg-prose\s+q::before\s*,\s*\.msg-prose\s+q::after\s*\{[^}]*content:\s*none\s*;/,
  );
  const readerCss = fs.readFileSync(path.join(staticRoot, 'scenes', 'reader.css'), 'utf8');
  assert.doesNotMatch(readerCss, /:is\(\[data-theme="crimson"\],\s*\[data-theme="sky"\]\)\s+#messageList\s+q/);
});

console.log(`\n${passed} message-renderer tests passed`);
