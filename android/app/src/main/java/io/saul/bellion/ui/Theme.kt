package io.saul.bellion.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextFieldDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp

/** The desktop app's colours (internal/nui/theme.go). */
object Bc {
    val Bg = Color(0xFF0E1016)
    val Card = Color(0xFF161923)
    val CardBorder = Color(0xFF262C3D)
    val Elevated = Color(0xFF1A1E2B)
    val Button = Color(0xFF202535)
    val ButtonDisabled = Color(0xFF161924)
    val InputBg = Color(0xFF12151F)
    val InputBorder = Color(0xFF2C3347)
    val Accent = Color(0xFF6C7BFF)
    val AccentFill = Color(0x306C7BFF)
    val Text = Color(0xFFEEF0F7)
    val TextDim = Color(0xFF8B93A8)
    val TextDisabled = Color(0xFF565E73)
    val Separator = Color(0xFF232838)
    val Danger = Color(0xFFE04848)
    val Success = Color(0xFF3CCB7F)
    val SuccessBg = Color(0x223CCB7F)
    val Warning = Color(0xFFF0AD4E)
    val WarningBg = Color(0x22F0AD4E)
    val Avatars = listOf(
        Color(0xFF5B6AF0), Color(0xFF2A9D8F), Color(0xFFD9536F), Color(0xFFC87D28),
        Color(0xFF35A46C), Color(0xFF8B5CF6), Color(0xFF2E8BC0), Color(0xFFD96248),
    )
}

private val colors = darkColorScheme(
    primary = Bc.Accent,
    onPrimary = Color.White,
    primaryContainer = Bc.AccentFill,
    onPrimaryContainer = Bc.Text,
    secondary = Bc.Accent,
    background = Bc.Bg,
    onBackground = Bc.Text,
    surface = Bc.Card,
    onSurface = Bc.Text,
    surfaceVariant = Bc.Elevated,
    onSurfaceVariant = Bc.TextDim,
    surfaceContainer = Bc.Card,
    surfaceContainerHigh = Bc.Elevated,
    surfaceContainerHighest = Bc.Button,
    surfaceContainerLow = Bc.Card,
    outline = Bc.InputBorder,
    outlineVariant = Bc.Separator,
    error = Bc.Danger,
    onError = Color.White,
)

private val type = Typography(
    headlineSmall = TextStyle(fontSize = 24.sp, lineHeight = 30.sp, fontWeight = FontWeight.SemiBold, letterSpacing = 0.sp),
    titleLarge = TextStyle(fontSize = 20.sp, lineHeight = 26.sp, fontWeight = FontWeight.SemiBold),
    titleMedium = TextStyle(fontSize = 16.sp, lineHeight = 22.sp, fontWeight = FontWeight.SemiBold),
    titleSmall = TextStyle(fontSize = 14.sp, lineHeight = 20.sp, fontWeight = FontWeight.SemiBold),
    bodyLarge = TextStyle(fontSize = 16.sp, lineHeight = 22.sp),
    bodyMedium = TextStyle(fontSize = 14.sp, lineHeight = 20.sp),
    bodySmall = TextStyle(fontSize = 12.sp, lineHeight = 16.sp),
    labelLarge = TextStyle(fontSize = 14.sp, lineHeight = 20.sp, fontWeight = FontWeight.Medium),
    labelMedium = TextStyle(fontSize = 12.sp, lineHeight = 16.sp, fontWeight = FontWeight.Medium),
)

@Composable
fun BellionTheme(content: @Composable () -> Unit) =
    MaterialTheme(colorScheme = colors, typography = type, content = content)

/** A desktop-style card: card background, 1 dp border, 12 dp corners. */
@Composable
fun BCard(modifier: Modifier = Modifier, padding: PaddingValues = PaddingValues(16.dp), content: @Composable ColumnScope.() -> Unit) {
    Column(
        modifier
            .clip(RoundedCornerShape(12.dp))
            .background(Bc.Card)
            .border(1.dp, Bc.CardBorder, RoundedCornerShape(12.dp))
            .padding(padding),
        verticalArrangement = Arrangement.spacedBy(10.dp),
        content = content,
    )
}

@Composable
fun CardTitle(text: String, sub: String? = null) {
    Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
        Text(text, style = MaterialTheme.typography.titleMedium, color = Bc.Text)
        if (sub != null) Text(sub, style = MaterialTheme.typography.bodyMedium, color = Bc.TextDim)
    }
}

@Composable
fun PrimaryButton(text: String, onClick: () -> Unit, modifier: Modifier = Modifier, enabled: Boolean = true, icon: (@Composable () -> Unit)? = null) {
    Button(
        onClick, modifier, enabled = enabled, shape = RoundedCornerShape(8.dp),
        colors = ButtonDefaults.buttonColors(containerColor = Bc.Accent, contentColor = Color.White, disabledContainerColor = Bc.ButtonDisabled, disabledContentColor = Bc.TextDisabled),
        contentPadding = PaddingValues(horizontal = 18.dp, vertical = 12.dp),
    ) { ButtonContent(text, icon) }
}

@Composable
fun SecondaryButton(text: String, onClick: () -> Unit, modifier: Modifier = Modifier, enabled: Boolean = true, icon: (@Composable () -> Unit)? = null) {
    Button(
        onClick, modifier, enabled = enabled, shape = RoundedCornerShape(8.dp),
        colors = ButtonDefaults.buttonColors(containerColor = Bc.Button, contentColor = Bc.Text, disabledContainerColor = Bc.ButtonDisabled, disabledContentColor = Bc.TextDisabled),
        border = BorderStroke(1.dp, Bc.CardBorder),
        contentPadding = PaddingValues(horizontal = 18.dp, vertical = 12.dp),
    ) { ButtonContent(text, icon) }
}

@Composable
fun DangerButton(text: String, onClick: () -> Unit, modifier: Modifier = Modifier, icon: (@Composable () -> Unit)? = null) {
    Button(
        onClick, modifier, shape = RoundedCornerShape(8.dp),
        colors = ButtonDefaults.buttonColors(containerColor = Bc.Danger, contentColor = Color.White),
        contentPadding = PaddingValues(horizontal = 18.dp, vertical = 12.dp),
    ) { ButtonContent(text, icon) }
}

@Composable
private fun RowScope.ButtonContent(text: String, icon: (@Composable () -> Unit)?) {
    if (icon != null) {
        Box(Modifier.size(18.dp), contentAlignment = Alignment.Center) { icon() }
        Box(Modifier.size(8.dp))
    }
    Text(text, style = MaterialTheme.typography.labelLarge)
}

@Composable
fun fieldColors() = OutlinedTextFieldDefaults.colors(
    focusedContainerColor = Bc.InputBg, unfocusedContainerColor = Bc.InputBg,
    focusedBorderColor = Bc.Accent, unfocusedBorderColor = Bc.InputBorder,
    focusedTextColor = Bc.Text, unfocusedTextColor = Bc.Text,
    focusedLabelColor = Bc.Accent, unfocusedLabelColor = Bc.TextDim,
    focusedPlaceholderColor = Bc.TextDisabled, unfocusedPlaceholderColor = Bc.TextDisabled,
    cursorColor = Bc.Accent,
)

/** A round avatar with the name's initial, in the desktop's palette. */
@Composable
fun Avatar(name: String, size: Int = 36) {
    val c = Bc.Avatars[(name.hashCode() and 0x7fffffff) % Bc.Avatars.size]
    Box(Modifier.size(size.dp).clip(CircleShape).background(c), contentAlignment = Alignment.Center) {
        Text(name.trim().take(1).uppercase().ifEmpty { "?" }, color = Color.White, fontSize = (size * 0.42).sp, fontWeight = FontWeight.SemiBold)
    }
}

/** A small rounded label (E2EE, owner, quality). */
@Composable
fun Pill(text: String, fg: Color, bg: Color, icon: (@Composable () -> Unit)? = null) {
    Row(
        Modifier.clip(RoundedCornerShape(50)).background(bg).padding(horizontal = 10.dp, vertical = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(5.dp),
    ) {
        if (icon != null) Box(Modifier.size(14.dp), contentAlignment = Alignment.Center) { icon() }
        Text(text, color = fg, style = MaterialTheme.typography.labelMedium)
    }
}

@Composable
fun Section(title: String, modifier: Modifier = Modifier) {
    Text(title.uppercase(), modifier.fillMaxWidth().padding(top = 8.dp, bottom = 2.dp), color = Bc.TextDim,
        style = MaterialTheme.typography.labelMedium, letterSpacing = 1.sp)
}
