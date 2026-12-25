/*
 * SillyTavern-compatible message Markdown and sanitizer pipeline.
 * The operation order follows public/script.js::messageFormatting and
 * public/scripts/chats.js::encodeStyleTags/decodeStyleTags in upstream ST.
 * CSS is scoped to the message bubble and user classes are namespaced like ST.
 */
function createUnderscoreExtension() {
  try {
    return [{
      type: 'output',
      regex: new RegExp('(<code(?:\\s+[^>]*)?>[\\s\\S]*?<\\/code>|<style(?:\\s+[^>]*)?>[\\s\\S]*?<\\/style>)|\\b(?<!_)_(?!_)(.*?)(?<!_)_(?!_)\\b', 'gi'),
      replace(match, tagContent, italicContent) {
        if (tagContent) return match;
        return italicContent ? `<em>${italicContent}</em>` : match;
      },
    }];
  } catch {
    return [];
  }
}

const ST_MARKDOWN_OPTIONS = Object.freeze({
  emoji: true,
  literalMidWordUnderscores: true,
  parseImgDimensions: true,
  tables: true,
  underline: true,
  simpleLineBreaks: true,
  strikethrough: true,
  disableForced4SpacesIndentedSublists: true,
  extensions: createUnderscoreExtension(),
});

let converter;
let purifierHooksInstalled = false;

function getConverter() {
  if (!converter) {
    if (!globalThis.showdown?.Converter) throw new Error('Showdown is not loaded');
    converter = new globalThis.showdown.Converter(ST_MARKDOWN_OPTIONS);
  }
  return converter;
}

function installPurifierHooks() {
  const purifier = globalThis.DOMPurify;
  if (!purifier?.addHook || purifierHooksInstalled) return;
  purifierHooksInstalled = true;

  purifier.addHook('afterSanitizeAttributes', node => {
    if ('target' in node) {
      node.setAttribute('target', '_blank');
      node.setAttribute('rel', 'noopener');
    }
  });
  purifier.addHook('uponSanitizeAttribute', (node, data, config) => {
    if (!config.MESSAGE_SANITIZE || data.attrName !== 'class' || !data.attrValue) return;
    const permitted = ['BUTTON', 'DIV'];
    if (config.MESSAGE_ALLOW_SYSTEM_UI && node.classList?.contains('menu_button') && permitted.includes(node.nodeName)) return;
    data.attrValue = data.attrValue.split(' ').map(name =>
      name.startsWith('fa-') || name.startsWith('note-') || name === 'monospace' || name.startsWith('custom-')
        ? name
        : `custom-${name}`,
    ).join(' ');
  });
  purifier.addHook('uponSanitizeElement', (node, _data, config) => {
    if (!config.MESSAGE_SANITIZE || !(node instanceof HTMLUnknownElement)) return;
    node.innerHTML = node.innerHTML.trim();
    const walker = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
    const candidates = [];
    while (walker.nextNode()) {
      const textNode = walker.currentNode;
      if (textNode.data.includes('\n') && !textNode.parentElement?.closest('pre')) candidates.push(textNode);
    }
    for (const textNode of candidates) {
      const fragment = document.createDocumentFragment();
      const parts = textNode.data.split('\n');
      parts.forEach((part, index) => {
        if (part) fragment.append(document.createTextNode(part));
        if (index < parts.length - 1) fragment.append(document.createElement('br'));
      });
      textNode.replaceWith(fragment);
    }
  });
}

function encodeStyleTags(text) {
  const styleRegex = /<style>(.+?)<\/style>/gims;
  return text.replaceAll(styleRegex, (_whole, body) => `<custom-style>${encodeURIComponent(body)}</custom-style>`);
}

function decodeStyleTags(text, prefix = '.msg-prose ') {
  const styleDecodeRegex = /<custom-style>(.+?)<\/custom-style>/gms;
  const cssTools = globalThis.cssTools?.default || globalThis.cssTools;
  const mediaAllowed = false;

  function sanitizeSelector(selector) {
    const pseudoClasses = ['has', 'not', 'where', 'is', 'matches', 'any'];
    const pseudoRegex = new RegExp(`:(${pseudoClasses.join('|')})\\(([^)]+)\\)`, 'g');
    selector = selector.replace(pseudoRegex, (_match, pseudoClass, content) =>
      `:${pseudoClass}(${sanitizeSimpleSelector(content)})`,
    );
    return sanitizeSimpleSelector(selector);
  }
  function sanitizeSimpleSelector(selector) {
    return selector.split(/\s+/).map(part => part.replace(/\.([\w-]+)/g, (match, className) =>
      className.startsWith('custom-') ? match : `.custom-${className}`,
    )).join(' ');
  }
  function sanitizeRule(rule) {
    if (Array.isArray(rule.selectors)) {
      rule.selectors = rule.selectors.map(selector => selector ? prefix + sanitizeSelector(selector) : selector);
    }
    if (!mediaAllowed && Array.isArray(rule.declarations)) {
      // css-tools keeps CSS comments in the declarations array (type: 'comment',
      // no `value`) and some at-rule entries omit it; only inspect string values.
      rule.declarations = rule.declarations.filter(declaration => {
        if (typeof declaration?.value !== 'string') return true;
        return !declaration.value.includes('://');
      });
    }
  }
  function sanitizeRuleSet(ruleSet) {
    if (Array.isArray(ruleSet.selectors) || Array.isArray(ruleSet.declarations)) sanitizeRule(ruleSet);
    if (Array.isArray(ruleSet.rules)) {
      ruleSet.rules = ruleSet.rules.filter(rule => rule.type !== 'import');
      for (const rule of ruleSet.rules) sanitizeRuleSet(rule);
    }
  }

  return text.replaceAll(styleDecodeRegex, (_whole, encoded) => {
    try {
      if (!cssTools?.parse || !cssTools?.stringify) throw new Error('CSS parser is not loaded');
      const ast = cssTools.parse(decodeURIComponent(encoded).replaceAll(/<br\/>/g, ''));
      if (ast?.stylesheet) sanitizeRuleSet(ast.stylesheet);
      const styleText = cssTools.stringify(ast).replace(/<\//g, '<\\/');
      return `<style>${styleText}</style>`;
    } catch (error) {
      return `CSS ERROR: ${error}`;
    }
  });
}

function convertQuotes(text) {
  text = text.replace(/<([^>]+)>/g, (_whole, contents) => `<${contents.replace(/"/g, '\ufffe')}>`);
  text = text.replace(
    /<style>[\s\S]*?<\/style>|```[\s\S]*?```|~~~[\s\S]*?~~~|``[\s\S]*?``|`[\s\S]*?`|(".*?")|(“.*?”)|(«.*?»)|(「.*?」)|(『.*?』)|(＂.*?＂)/gim,
    (match, english, curly, guillemet, corner, whiteCorner, fullwidth) => {
      if (english) return `<q>"${english.slice(1, -1)}"</q>`;
      if (curly) return `<q>“${curly.slice(1, -1)}”</q>`;
      if (guillemet) return `<q>«${guillemet.slice(1, -1)}»</q>`;
      if (corner) return `<q>「${corner.slice(1, -1)}」</q>`;
      if (whiteCorner) return `<q>『${whiteCorner.slice(1, -1)}』</q>`;
      if (fullwidth) return `<q>＂${fullwidth.slice(1, -1)}＂</q>`;
      return match;
    },
  );
  return text.replace(/\ufffe/g, '"');
}

export function markdownRuleApplies(rule, placement, depth) {
  if (!rule?.markdownOnly || rule.disabled) return false;
  const placements = Array.isArray(rule.places) ? rule.places : rule.placement;
  if (Array.isArray(placements) && !placements.includes(placement)) return false;
  if (typeof depth === 'number') {
    if (rule.minDepth != null && !Number.isNaN(Number(rule.minDepth)) && Number(rule.minDepth) >= -1 && depth < Number(rule.minDepth)) return false;
    if (rule.maxDepth != null && !Number.isNaN(Number(rule.maxDepth)) && Number(rule.maxDepth) >= 0 && depth > Number(rule.maxDepth)) return false;
  }
  return true;
}

export const FORMAT_CACHE_LIMIT = 500;
const formatCache = new Map();

export function clearFormatCache() {
  formatCache.clear();
}

export function formatSTMessage(rawText) {
  if (!rawText) return '';
  const key = String(rawText);
  const cached = formatCache.get(key);
  if (cached !== undefined) {
    formatCache.delete(key);
    formatCache.set(key, cached);
    return cached;
  }
  installPurifierHooks();
  const showdown = getConverter();
  let html = convertQuotes(key)
    .replaceAll('\\begin{align*}', '$$')
    .replaceAll('\\end{align*}', '$$');
  html = showdown.makeHtml(html);
  // Match SillyTavern's Firefox newline workaround for rendered code blocks.
  html = html.replace(/<code(.*)>[\s\S]*?<\/code>/g, match => match.replace(/\n/g, '\u0000'));
  html = html.replace(/\u0000/g, '\n').trim();
  html = html.replace(/<code(.*)>[\s\S]*?<\/code>/g, match => match.replace(/&amp;/g, '&'));
  html = encodeStyleTags(html);
  html = globalThis.DOMPurify.sanitize(html, {
    RETURN_DOM: false,
    RETURN_DOM_FRAGMENT: false,
    RETURN_TRUSTED_TYPE: false,
    MESSAGE_SANITIZE: true,
    ADD_TAGS: ['custom-style'],
  });
  const result = decodeStyleTags(html, '.msg-prose ');
  if (formatCache.size >= FORMAT_CACHE_LIMIT) {
    formatCache.delete(formatCache.keys().next().value);
  }
  formatCache.set(key, result);
  return result;
}
