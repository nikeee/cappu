import java.lang.String;
import java.lang.annotation.ElementType;

@Rt(
    value = "hi",
    n = 5,
    l = 9L,
    d = 1.5,
    b = true,
    c = String.class,
    e = ElementType.METHOD,
    arr = {"a", "b"},
    nested = @Cl(x = 7))
@Cl(x = 3)
public class AnnAll {
  @Rt("f")
  int field;

  @Rt("m")
  public int m(@Rt("p") int arg0, @Cl(x = 1) int arg1) {
    return arg0 + arg1;
  }
}
