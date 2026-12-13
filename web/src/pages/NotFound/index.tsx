import { useNavigate } from 'react-router-dom'
import { useI18n } from "@/contexts/I18nContext";

const NotFound = () => {
  const { t } = useI18n();
  const navigate = useNavigate()

  return (
    <div style={{
      display: 'flex',
      flexDirection: 'column',
      alignItems: 'center',
      justifyContent: 'center',
      minHeight: '100vh',
      textAlign: 'center',
      padding: '2rem',
    }}>
      <div style={{ fontSize: 120, fontWeight: 500, lineHeight: 1, letterSpacing: -4 }}>
        <span style={{ color: '#534AB7' }}>4</span>
        <span style={{ opacity: 0.12 }}>0</span>
        <span style={{ color: '#534AB7' }}>4</span>
      </div>

      <div style={{
        width: 80, height: 80, borderRadius: '50%',
        background: '#EEEDFE',
        display: 'flex', alignItems: 'center', justifyContent: 'center',
        margin: '1.5rem auto 1rem',
        fontSize: 36, color: '#534AB7',
      }}>
        🗺️
      </div>

      <h1 style={{ fontSize: 22, fontWeight: 500, margin: '0 0 0.5rem' }}>{t("页面不存在")}</h1>
      <p style={{ color: '#888', margin: '0 0 2rem', maxWidth: 320 }}>
        {t("你访问的页面已被移除或从未存在，请检查链接是否正确")}</p>

      <button
        onClick={() => navigate('/')}
        style={{
          display: 'inline-flex', alignItems: 'center', gap: 6,
          padding: '10px 24px',
          background: '#534AB7', color: '#EEEDFE',
          border: 'none', borderRadius: 8,
          fontSize: 14, fontWeight: 500, cursor: 'pointer',
        }}
      >
        {t("回到首页")}</button>
    </div>
  )
}

export default NotFound