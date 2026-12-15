-- 删除网站时连带删除其专属会话，避免留存失去网站范围隔离的旧对话与消息。
ALTER TABLE conversations DROP CONSTRAINT IF EXISTS conversations_site_id_fkey;
ALTER TABLE conversations
  ADD CONSTRAINT conversations_site_id_fkey FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE;
