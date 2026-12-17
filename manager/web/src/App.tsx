import { lazy, Suspense } from 'react';
import { Navigate, Route, Routes, useLocation } from 'react-router-dom';
import { AppShell } from './components/AppShell';
import { LoadingState } from './components/PageState';

const GatewayWorkbenchPage = lazy(() => import('./pages/GatewayWorkbenchPage'));
const PointsPage = lazy(() => import('./pages/PointsPage'));
const OperationsPage = lazy(() => import('./pages/OperationsPage'));
const SettingsPage = lazy(() => import('./pages/SettingsPage'));

function CommandsRedirect() {
  const { search } = useLocation();
  const next = new URLSearchParams();
  next.set('tab', 'commands');
  for (const [key, value] of new URLSearchParams(search)) {
    if (key !== 'tab') next.append(key, value);
  }
  return <Navigate replace to={`/operations?${next.toString()}`} />;
}

export default function App() {
  return (
    <Routes>
      <Route element={<AppShell />}>
        <Route index element={<Suspense fallback={<LoadingState />}><GatewayWorkbenchPage /></Suspense>} />
        <Route path="points" element={<Suspense fallback={<LoadingState />}><PointsPage /></Suspense>} />
        <Route path="operations" element={<Suspense fallback={<LoadingState />}><OperationsPage /></Suspense>} />
        <Route path="settings" element={<Suspense fallback={<LoadingState />}><SettingsPage /></Suspense>} />
        <Route path="groups" element={<Navigate replace to="/" />} />
        <Route path="sources" element={<Navigate replace to="/" />} />
        <Route path="commands" element={<CommandsRedirect />} />
        <Route path="*" element={<Navigate replace to="/" />} />
      </Route>
    </Routes>
  );
}
