/* Local compatibility shim for StageDog tavern_resource "自动关闭前端卡不兼容选项". */
(() => {
  try {
    const S = window.SillyTavern;
    if (!S) return;
    const p = S.powerUserSettings || (S.powerUserSettings = {});
    for (const key of ['auto_fix_generated_markdown', 'trim_sentences', 'forbid_external_media', 'encode_tags']) p[key] = false;
    try { S.saveSettingsDebounced?.(); } catch {}
  } catch (e) { console.warn('[pi-tavern] frontend-options shim', e); }
})();
