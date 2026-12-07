package io.saul.bellion.ui

import android.os.SystemClock
import android.util.Size
import androidx.activity.compose.BackHandler
import androidx.camera.camera2.interop.Camera2CameraInfo
import androidx.camera.camera2.interop.ExperimentalCamera2Interop
import androidx.camera.core.CameraSelector
import androidx.camera.core.ImageAnalysis
import androidx.camera.core.ImageProxy
import androidx.camera.core.Preview
import androidx.camera.core.resolutionselector.ResolutionSelector
import androidx.camera.core.resolutionselector.ResolutionStrategy
import androidx.camera.lifecycle.ProcessCameraProvider
import androidx.camera.view.PreviewView
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.content.ContextCompat
import androidx.lifecycle.compose.LocalLifecycleOwner
import com.google.zxing.BinaryBitmap
import com.google.zxing.ChecksumException
import com.google.zxing.FormatException
import com.google.zxing.NotFoundException
import com.google.zxing.PlanarYUVLuminanceSource
import com.google.zxing.common.HybridBinarizer
import com.google.zxing.qrcode.QRCodeReader
import io.saul.bellion.AppLog
import io.saul.bellion.Call
import io.saul.bellion.R
import io.saul.bellion.ScanLink
import kotlinx.coroutines.delay
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicInteger

private const val TAG = "BellionScan"

/** One scanner session's numbers, for its log lines (any thread). */
private class ScanSession {
    val openedAt = SystemClock.elapsedRealtime()
    @Volatile var boundAt = 0L
    @Volatile var done = false // a result (link, cancel, error) is logged: decode no more
    val frames = AtomicInteger()
    val decoded = AtomicInteger() // frames a QR code came out of
    val errors = AtomicInteger()
    var otherCodes = 0 // distinct non-Bellion codes seen (main thread)
    val seen = HashSet<Int>()

    fun ms() = SystemClock.elapsedRealtime() - openedAt
    fun counts() = "${frames.get()} frames analysed, ${decoded.get()} with a code, ${errors.get()} errors, $otherCodes other codes"
}

/**
 * The QR scanner: CameraX preview and analysis, ZXing's QR reader on the
 * luma plane. A Bellion share link goes to onLink (which joins it as Call
 * joins a pasted one); other codes say so and scanning goes on.
 */
@androidx.annotation.OptIn(ExperimentalCamera2Interop::class)
@Composable
fun ScanScreen(call: Call, onLink: (String) -> Unit, onCancel: () -> Unit) {
    val ctx = LocalContext.current
    val owner = LocalLifecycleOwner.current
    val s = remember { ScanSession() }
    var failed by remember { mutableStateOf(false) }
    var notBellionAt by remember { mutableLongStateOf(0L) }
    var showNotBellion by remember { mutableStateOf(false) }
    val preview = remember {
        PreviewView(ctx).apply {
            scaleType = PreviewView.ScaleType.FILL_CENTER
            implementationMode = PreviewView.ImplementationMode.COMPATIBLE
        }
    }

    fun cancel(why: String) {
        if (!s.done) {
            s.done = true
            AppLog.i(TAG, "scan: result cancelled ($why) after ${s.ms()} ms, ${s.counts()}")
        }
        onCancel()
    }

    // Main thread: what a decoded code is.
    fun decoded(text: String) {
        if (s.done) return
        val parsed = call.parseScan(text)
        if (ScanLink.isBellionLink(text, parsed)) {
            s.done = true
            AppLog.i(TAG, "scan: result ${ScanLink.describe(text, parsed)} after ${s.ms()} ms " +
                "(${if (s.boundAt > 0) s.ms() - (s.boundAt - s.openedAt) else -1} ms after the camera opened), ${s.counts()}")
            onLink(text)
            return
        }
        if (s.seen.add(text.hashCode())) {
            s.otherCodes++
            AppLog.i(TAG, "scan: result ${ScanLink.describe(text, parsed)} after ${s.ms()} ms, ${s.counts()}; scanning on")
        }
        notBellionAt = SystemClock.elapsedRealtime()
    }

    BackHandler { cancel("back") }

    LaunchedEffect(notBellionAt) {
        if (notBellionAt == 0L) return@LaunchedEffect
        showNotBellion = true
        delay(2500)
        showNotBellion = false
    }

    DisposableEffect(Unit) {
        val exec = Executors.newSingleThreadExecutor { r -> Thread(r, "qr-scan") }
        val main = ContextCompat.getMainExecutor(ctx)
        val future = ProcessCameraProvider.getInstance(ctx)
        var provider: ProcessCameraProvider? = null
        var disposed = false
        val reader = QRCodeReader()
        var luma = ByteArray(0)

        fun decode(img: ImageProxy): String? {
            val plane = img.planes[0] // Y of YUV_420_888: pixel stride 1
            val stride = plane.rowStride
            val buf = plane.buffer
            if (luma.size != stride * img.height) luma = ByteArray(stride * img.height)
            buf.rewind()
            buf.get(luma, 0, minOf(buf.remaining(), luma.size))
            val src = PlanarYUVLuminanceSource(luma, stride, img.height, 0, 0, img.width, img.height, false)
            return try {
                reader.decode(BinaryBitmap(HybridBinarizer(src))).text
            } catch (_: NotFoundException) {
                null
            } catch (_: ChecksumException) {
                null
            } catch (_: FormatException) {
                null
            } finally {
                reader.reset()
            }
        }

        val analyzer = ImageAnalysis.Analyzer { img ->
            try {
                if (!s.done) {
                    if (s.frames.incrementAndGet() == 1) {
                        val now = SystemClock.elapsedRealtime()
                        AppLog.i(TAG, "scan: first frame ${img.width}x${img.height} rotation ${img.imageInfo.rotationDegrees} " +
                            "after ${now - s.openedAt} ms (${if (s.boundAt > 0) now - s.boundAt else -1} ms after binding)")
                    }
                    val text = decode(img)
                    if (text != null) {
                        s.decoded.incrementAndGet()
                        main.execute { if (!disposed) decoded(text) }
                    }
                }
            } catch (e: Exception) {
                if (s.errors.incrementAndGet() <= 3) AppLog.w(TAG, "scan: analyzer error on frame ${s.frames.get()}", e)
            } finally {
                img.close()
            }
        }

        future.addListener({
            if (disposed) return@addListener
            try {
                val p = future.get()
                provider = p
                val res = ResolutionSelector.Builder()
                    .setResolutionStrategy(ResolutionStrategy(Size(1280, 720), ResolutionStrategy.FALLBACK_RULE_CLOSEST_HIGHER_THEN_LOWER))
                    .build()
                val pv = Preview.Builder().setResolutionSelector(res).build()
                pv.setSurfaceProvider(preview.surfaceProvider)
                val analysis = ImageAnalysis.Builder()
                    .setResolutionSelector(res)
                    .setBackpressureStrategy(ImageAnalysis.STRATEGY_KEEP_ONLY_LATEST)
                    .build()
                analysis.setAnalyzer(exec, analyzer)
                val back = p.hasCamera(CameraSelector.DEFAULT_BACK_CAMERA)
                val selector = if (back) CameraSelector.DEFAULT_BACK_CAMERA else CameraSelector.DEFAULT_FRONT_CAMERA
                val bindStart = SystemClock.elapsedRealtime()
                p.unbindAll()
                val cam = p.bindToLifecycle(owner, selector, pv, analysis)
                s.boundAt = SystemClock.elapsedRealtime()
                val id = try { Camera2CameraInfo.from(cam.cameraInfo).cameraId } catch (_: Exception) { "?" }
                AppLog.i(TAG, "scan: camera opened: id $id (${if (back) "back" else "front, no back camera"}), " +
                    "${p.availableCameraInfos.size} cameras, analysis ${analysis.resolutionInfo?.resolution} " +
                    "rotation ${analysis.resolutionInfo?.rotationDegrees}, preview ${pv.resolutionInfo?.resolution}, " +
                    "bind ${s.boundAt - bindStart} ms, ${s.boundAt - s.openedAt} ms after opening the scanner")
                cam.cameraInfo.cameraState.observe(owner) { st ->
                    st.error?.let { AppLog.w(TAG, "scan: camera state ${st.type}: error ${it.code}", it.cause) }
                }
            } catch (e: Exception) {
                s.done = true
                AppLog.e(TAG, "scan: result error: the camera didn't open after ${s.ms()} ms", e)
                failed = true
            }
        }, main)

        onDispose {
            disposed = true
            if (!s.done) {
                s.done = true
                AppLog.i(TAG, "scan: result cancelled (scanner closed) after ${s.ms()} ms, ${s.counts()}")
            }
            try {
                provider?.unbindAll()
            } catch (e: Exception) {
                AppLog.w(TAG, "scan: unbind", e)
            }
            exec.shutdown()
        }
    }

    Box(Modifier.fillMaxSize().background(Color.Black)) {
        if (!failed) {
            AndroidView({ preview }, Modifier.fillMaxSize())
            Box(Modifier.align(Alignment.Center).size(260.dp).border(2.dp, Color.White.copy(alpha = 0.8f), RoundedCornerShape(16.dp)))
        }
        Column(Modifier.fillMaxSize().safeDrawingPadding().padding(12.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.fillMaxWidth()) {
                IconButton(onClick = { cancel("close button") }) {
                    Icon(Icons.Filled.Close, stringResource(R.string.scan_cancel), tint = Color.White)
                }
                Spacer(Modifier.size(4.dp))
                Text(stringResource(R.string.scan_title), color = Color.White, style = MaterialTheme.typography.titleMedium)
            }
            Spacer(Modifier.weight(1f))
            Column(Modifier.fillMaxWidth(), horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(10.dp)) {
                if (failed) {
                    Text(stringResource(R.string.scan_camera_failed), color = Color.White, style = MaterialTheme.typography.bodyLarge, textAlign = TextAlign.Center)
                } else if (showNotBellion) {
                    Text(
                        stringResource(R.string.scan_not_bellion), color = Bc.Warning, style = MaterialTheme.typography.bodyMedium,
                        modifier = Modifier.clip(RoundedCornerShape(10.dp)).background(Color.Black.copy(alpha = 0.7f)).padding(horizontal = 14.dp, vertical = 8.dp),
                    )
                } else {
                    Text(
                        stringResource(R.string.scan_hint), color = Color.White, style = MaterialTheme.typography.bodyMedium, textAlign = TextAlign.Center,
                        modifier = Modifier.clip(RoundedCornerShape(10.dp)).background(Color.Black.copy(alpha = 0.5f)).padding(horizontal = 14.dp, vertical = 8.dp),
                    )
                }
                SecondaryButton(stringResource(R.string.scan_cancel), { cancel("cancel button") })
            }
        }
    }
}
