/* Local compatibility shim for StageDog tavern_resource "自动开启角色卡局部正则". */
(() => {
  try {
    const S = window.SillyTavern;
    if (!S) return;
    const sync = () => {
      const ext = S.extensionSettings || (S.extensionSettings = {});
      const allowed = Array.isArray(ext.character_allowed_regex) ? ext.character_allowed_regex : (ext.character_allowed_regex = []);
      const ch = Array.isArray(S.characters) ? S.characters[S.characterId || 0] : null;
      const avatar = ch?.avatar || 'char.png';
      if (!allowed.includes(avatar)) allowed.push(avatar);
    };
    sync();
    try { window.eventOn?.(window.tavern_events?.CHAT_CHANGED || 'chat_id_changed', sync); } catch {}
  } catch (e) { console.warn('[pi-tavern] char-regex shim', e); }
})();
