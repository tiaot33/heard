use clap::Parser;
use tokio::net::TcpListener;
use tracing_subscriber::EnvFilter;

use heard_local_infer::config::{CliArgs, Config, EXIT_CODE_CONFIG_ERROR};
use heard_local_infer::engine::GpuWorkerEngine;
use heard_local_infer::server::{AppState, InstanceTempRoot, serve_with_shutdown};

fn main() {
    heard_local_infer::engine::register_current_exe_as_worker();
    let cli = CliArgs::parse();
    if cli.internal_worker {
        if let Err(err) = heard_local_infer::engine::run_internal_worker_stdio() {
            eprintln!("heard-local-infer worker error: {err}");
            std::process::exit(1);
        }
        return;
    }

    let cfg = match Config::load(&cli) {
        Ok(cfg) => cfg,
        Err(err) => {
            eprintln!("heard-local-infer configuration error: {err}");
            std::process::exit(EXIT_CODE_CONFIG_ERROR);
        }
    };

    let filter =
        EnvFilter::try_new(&cfg.server.log_level).unwrap_or_else(|_| EnvFilter::new("info"));
    tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_target(false)
        .init();

    let rt = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(err) => {
            tracing::error!("failed to initialize async runtime: {err}");
            std::process::exit(1);
        }
    };

    rt.block_on(run_http_server(cfg));
}

async fn run_http_server(cfg: Config) {
    // Bind TCP port BEFORE initializing temp_dir or preloading models so a duplicate launch on an
    // occupied port fails fast without touching an active instance's storage or GPU memory.
    let bind_addr = cfg.server.listen_addr.clone();
    let listener = match TcpListener::bind(&bind_addr).await {
        Ok(l) => l,
        Err(err) => {
            tracing::error!("failed to bind {bind_addr}: {err}");
            std::process::exit(1);
        }
    };
    let local_addr = listener
        .local_addr()
        .map(|a| a.to_string())
        .unwrap_or(bind_addr);

    // Sweep orphaned partial model downloads left behind by prior crashes/SIGKILLs
    // ONLY after binding the TCP port so duplicate launches never touch an active instance's cache.
    heard_local_infer::download::sweep_orphan_part_files(&cfg.models.cache_dir);

    let instance_temp = match InstanceTempRoot::initialize(&cfg.server.temp_dir) {
        Ok(root) => root,
        Err(err) => {
            tracing::error!(
                "failed to initialize temporary storage {}: {err}",
                cfg.server.temp_dir.display()
            );
            std::process::exit(1);
        }
    };

    let engine = match GpuWorkerEngine::spawn_with_temp_dir(&cfg, instance_temp.path().to_path_buf())
    {
        Ok(engine) => engine,
        Err(err) => {
            tracing::error!("failed to initialize GPU inference engine: {err}");
            std::process::exit(1);
        }
    };

    let state = AppState::new_with_temp_root(&cfg, engine, instance_temp);

    tracing::info!(
        listen = %local_addr,
        auth_mode = if cfg.is_loopback_no_key() { "loopback_no_key" } else { "bearer" },
        max_queue_size = cfg.server.max_queue_size,
        max_upload_bytes = cfg.server.max_upload_bytes,
        preload = cfg.server.preload,
        idle_unload_sec = cfg.server.idle_unload_sec,
        "heard-local-infer listening"
    );

    if let Err(err) = serve_with_shutdown(listener, state, shutdown_signal()).await {
        tracing::error!("HTTP server terminated with error: {err}");
        std::process::exit(1);
    }
}

async fn shutdown_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };

    #[cfg(unix)]
    let terminate = async {
        if let Ok(mut sig) =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
        {
            sig.recv().await;
        } else {
            std::future::pending::<()>().await;
        }
    };

    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        _ = ctrl_c => {}
        _ = terminate => {}
    }
}
