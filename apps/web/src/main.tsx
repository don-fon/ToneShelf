import React from 'react'
import ReactDOM from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { AuthGate } from './AuthGate'
import { takeLoginAccount } from './platform/login-link'
import './styles.css'

const client = new QueryClient({ defaultOptions: { queries: { staleTime: 5_000, retry: 1 } } })
const root = ReactDOM.createRoot(document.getElementById('root')!)
const initialAccount = takeLoginAccount()
root.render(<React.StrictMode><QueryClientProvider client={client}><AuthGate initialAccount={initialAccount}/></QueryClientProvider></React.StrictMode>)
