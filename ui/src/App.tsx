import { useEffect, useState } from 'react';
import { Routes, Route, NavLink } from 'react-router-dom';
import { api } from './api/client';
import { useApiStatus } from './api/status';
import { ApiDown } from './components/ApiDown';
import { Dashboard } from './pages/Dashboard';
import { Remotes } from './pages/Remotes';
import { RemoteDetail } from './pages/RemoteDetail';
import { Locals } from './pages/Locals';
import { LocalDetail } from './pages/LocalDetail';
import { Virtuals } from './pages/Virtuals';
import { Objects } from './pages/Objects';
import { Probe } from './pages/Probe';
import { GitHubApps, GitHubAppManifestCallback, GitHubAppManifestInstalled } from './pages/GitHubApps';
import './App.css';

const uiVersion = import.meta.env.VITE_APP_VERSION || 'dev';

export function App() {
  const { reachability } = useApiStatus();
  const [version, setVersion] = useState('');
  const up = reachability === 'up';

  useEffect(() => {
    if (!up) return;
    api.version().then((v) => setVersion(v.version), () => setVersion(''));
  }, [up]);

  if (reachability === 'down') return <ApiDown />;

  return (
    <div className="app">
      <nav className="sidebar">
        <div className="sidebar-brand">
          <span className="brand-icon">&#x2B22;</span>
          <span className="brand-text">ArtifactAPI</span>
        </div>
        <div className="sidebar-nav">
          <NavLink to="/" end>Dashboard</NavLink>
          <NavLink to="/remotes">Remotes</NavLink>
          <NavLink to="/locals">Locals</NavLink>
          <NavLink to="/virtuals">Virtuals</NavLink>
          <NavLink to="/github-apps">GitHub Apps</NavLink>
          <NavLink to="/probe">Test Remote</NavLink>
        </div>
        <div className="sidebar-footer">
          <span className="version">
            {[version && `api ${version}`, `ui ${uiVersion}`].filter(Boolean).join(' · ')}
          </span>
        </div>
      </nav>
      <main className="content">
        <Routes>
          <Route path="/" element={<Dashboard />} />
          <Route path="/remotes" element={<Remotes />} />
          <Route path="/remotes/:name" element={<RemoteDetail />} />
          <Route path="/remotes/:name/objects" element={<Objects />} />
          <Route path="/locals" element={<Locals />} />
          <Route path="/locals/:name" element={<LocalDetail />} />
          <Route path="/locals/:name/objects" element={<Objects />} />
          <Route path="/virtuals" element={<Virtuals />} />
          <Route path="/github-apps" element={<GitHubApps />} />
          <Route path="/github-apps/manifest/callback" element={<GitHubAppManifestCallback />} />
          <Route path="/github-apps/manifest/installed" element={<GitHubAppManifestInstalled />} />
          <Route path="/probe" element={<Probe />} />
        </Routes>
      </main>
    </div>
  );
}
